package openapi

import (
	"encoding/json"
	"fmt"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// 与 kin 的实例校验使用同一检索地址，保证相对 $id 和片段的解析基准一致。外部加载仍被禁用。
const exactOpenAPIDocumentURL = "https://example.com/schema.json"

// exactSchemaCompiler 复用标准精确校验器，仅接回文档库既有的 OpenAPI 行为。
// 编译后的图属于当前导出过程，不修改调用方快照或第三方实现。
type exactSchemaCompiler struct {
	compiler    *jsonschema.Compiler
	observer    *jsonschema.Compiler
	numbers     *exactNumberScope
	unreadable  map[*jsonschema.Schema][]string
	document    any
	direction   string
	legacy      bool
	adapted     map[*jsonschema.Schema]bool
	countMinima map[exactCountLocation]json.Number
	hasCount    bool
}

func newExactSchemaCompiler(document any, direction string, legacy bool, numbers *exactNumberScope) (*exactSchemaCompiler, error) {
	c := &exactSchemaCompiler{
		document: document, direction: direction, legacy: legacy, numbers: numbers,
		adapted: make(map[*jsonschema.Schema]bool),
	}
	input, guard, sources := exactNumberCompilerInput(document, func(schema *jsonschema.Schema, invalid []string) {
		if !legacy {
			numbers.guard(schema, invalid)
			return
		}
		// 旧方言先安装自己的格式校验和可空规则，受影响的节点沿同一次适配完成交接。
		if c.unreadable == nil {
			c.unreadable = make(map[*jsonschema.Schema][]string)
		}
		c.unreadable[schema] = invalid
	})
	newCompiler := func() (*jsonschema.Compiler, error) {
		compiler := jsonschema.NewCompiler()
		compiler.DefaultDraft(jsonschema.Draft2020)
		compiler.UseLoader(exactSchemaLocalLoader{})
		if legacy {
			// 现代编译保留原生正则失败及回退条件，旧访值器才转换 Unicode 码点。
			compiler.UseRegexpEngine(exactSchemaRegexp)
		}
		registerExactSchemaFormats(compiler, document)
		compiler.AssertFormat()
		return compiler, compiler.AddResource(exactOpenAPIDocumentURL, input)
	}
	compiler, err := newCompiler()
	if err != nil {
		return nil, err
	}
	c.compiler = compiler
	count := c.countVocabulary(sources)
	if guard != nil || count != nil {
		// 自定义词汇会影响第三方元 Schema 的选取。保留标准编译器作结构校验，
		// 只在发现越界字面量时，用相同资源的独立编译队列核对真正生效的断言。
		if c.observer, err = newCompiler(); err != nil {
			return nil, err
		}
		if guard != nil {
			c.observer.RegisterVocabulary(guard)
		}
		if count != nil {
			c.observer.RegisterVocabulary(count)
		}
		c.observer.AssertVocabs()
	}
	return c, nil
}

func (c *exactSchemaCompiler) Compile(location string) (*exactCompiledSchema, error) {
	schema, err := c.compiler.Compile(location)
	if err != nil {
		return nil, err
	}
	if c.observer != nil {
		if schema, err = c.observer.Compile(location); err != nil {
			return nil, err
		}
	}
	if c.legacy {
		if err := c.adaptLegacy(schema); err != nil {
			return nil, err
		}
	}
	return &exactCompiledSchema{Schema: schema, countMinima: c.countMinima, hasCount: c.hasCount}, nil
}

// 保留显式禁用外部引用的边界，不能因更换实例校验器而开放本地文件读取。
type exactSchemaLocalLoader struct{}

func (exactSchemaLocalLoader) Load(location string) (any, error) {
	return nil, fmt.Errorf("OpenAPI 不允许外部 Schema 资源：%s", location)
}

var exactSchemaUnicodeEscape = regexp.MustCompile(`\\u([0-9A-F]{4})`)

func exactSchemaRegexp(pattern string) (jsonschema.Regexp, error) {
	// 文档库允许的 Unicode 码点写法需继续由同一种 Go 正则语义解释。
	return regexp.Compile(exactSchemaUnicodeEscape.ReplaceAllString(pattern, `\x{${1}}`))
}

func (c *exactSchemaCompiler) adaptLegacy(schema *jsonschema.Schema) error {
	if schema == nil || c.adapted[schema] {
		return nil
	}
	c.adapted[schema] = true
	source, err := c.sourceSchema(schema.Location)
	if err != nil {
		return err
	}
	// 注解先写入，递归属性通过引用访问父节点时也能看到正确的方向。
	schema.ReadOnly, _ = source["readOnly"].(bool)
	schema.WriteOnly, _ = source["writeOnly"].(bool)
	// 旧访问器不执行动态引用；这些规则只由现代分支负责。
	schema.DynamicRef, schema.RecursiveRef = nil, nil
	for _, child := range exactSchemaChildren(schema) {
		if err := c.adaptLegacy(child); err != nil {
			return err
		}
	}
	if target := schema.Ref; target != nil {
		// 旧引用沿目标 Schema 传播注解，并在同一实例重复访问时终止循环。
		schema.ReadOnly = schema.ReadOnly || target.ReadOnly
		schema.WriteOnly = schema.WriteOnly || target.WriteOnly
		schema.Ref = nil
		jump := &jsonschema.Schema{Location: schema.Location, DraftVersion: schema.DraftVersion, Ref: target}
		schema.Extensions = append(schema.Extensions, exactLegacyReference{jump: jump})
	}
	if format, ok := source["format"].(string); ok && format != "" {
		var integer bool
		if schema.Types != nil {
			types := schema.Types.ToStrings()
			integer = slices.Contains(types, "integer") && !slices.Contains(types, "number")
		}
		schema.Format = &jsonschema.Format{Name: format, Validate: exactSchemaFormat(format, true, integer)}
	}
	if invalid := c.unreadable[schema]; len(invalid) != 0 {
		c.numbers.guard(schema, invalid)
	}
	if schema.UniqueItems {
		schema.UniqueItems = false
		schema.Extensions = append(schema.Extensions, exactLegacyUnique{})
	}
	if multiple := schema.MultipleOf; multiple != nil && !needsExactOpenAPINumbers(source["multipleOf"]) {
		factor, _ := multiple.Float64()
		rule := exactLegacyMultipleOf{
			native: &openapi3.Schema{MultipleOf: &factor},
			exact:  &jsonschema.Schema{Location: schema.Location, DraftVersion: schema.DraftVersion, MultipleOf: multiple},
		}
		schema.MultipleOf = nil
		schema.Extensions = append(schema.Extensions, rule)
	}
	c.adaptDirection(schema)
	if len(schema.Properties) != 0 || schema.AdditionalProperties != nil {
		schema.Extensions = append(schema.Extensions, exactLegacyProperties{fields: schema.Properties, additional: schema.AdditionalProperties})
		schema.Properties, schema.AdditionalProperties = nil, nil
	}
	adaptLegacyApplicators(schema, source, c.direction)
	return nil
}

// 只遍历已编译的 Schema 边，不将默认值、枚举、示例或业务扩展误当作关键字。
func exactSchemaChildren(schema *jsonschema.Schema) []*jsonschema.Schema {
	var children []*jsonschema.Schema
	value := reflect.ValueOf(schema).Elem()
	for i := range value.NumField() {
		field := value.Field(i)
		if !field.CanInterface() {
			continue
		}
		switch child := field.Interface().(type) {
		case *jsonschema.Schema:
			children = append(children, child)
		case []*jsonschema.Schema:
			children = append(children, child...)
		case map[string]*jsonschema.Schema:
			for _, target := range child {
				children = append(children, target)
			}
		case map[jsonschema.Regexp]*jsonschema.Schema:
			for _, target := range child {
				children = append(children, target)
			}
		case map[string]any:
			for _, target := range child {
				if target, ok := target.(*jsonschema.Schema); ok {
					children = append(children, target)
				}
			}
		case *jsonschema.DynamicRef:
			if child != nil {
				children = append(children, child.Ref)
			}
		}
	}
	return children
}

func (c *exactSchemaCompiler) sourceSchema(location string) (map[string]any, error) {
	parsed, err := url.Parse(location)
	if err != nil {
		return nil, err
	}
	if parsed.Fragment != "" && !strings.HasPrefix(parsed.Fragment, "/") {
		return nil, fmt.Errorf("编译 Schema 的位置不是 JSON 指针：%s", location)
	}
	switch node := (wireLocation{value: c.document}).atPointer(parsed.Fragment).value.(type) {
	case map[string]any:
		return node, nil
	case bool:
		// 布尔 Schema 不是空对象；调用方保留已编译的 true/false 规则。
		return nil, nil
	default:
		return nil, fmt.Errorf("找不到待编译的 Schema：%s", location)
	}
}

func (c *exactSchemaCompiler) adaptDirection(schema *jsonschema.Schema) {
	if c.direction == "" {
		return
	}
	blocked := make(map[string]string)
	for name, property := range schema.Properties {
		// OpenAPI 引用直接采用目标 Schema 的方向注解。
		seen := make(map[*jsonschema.Schema]bool)
		for property != nil && !seen[property] {
			seen[property] = true
			switch {
			case c.direction == "request" && property.ReadOnly:
				blocked[name] = "readOnly"
			case c.direction == "response" && property.WriteOnly:
				blocked[name] = "writeOnly"
			}
			property = property.Ref
		}
	}
	if len(blocked) == 0 {
		return
	}
	schema.Required = slices.DeleteFunc(slices.Clone(schema.Required), func(name string) bool { return blocked[name] != "" })
	schema.Extensions = append(schema.Extensions, exactLegacyDirection{properties: blocked, direction: c.direction})
}
