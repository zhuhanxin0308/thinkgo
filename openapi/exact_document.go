package openapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/oasdiff/yaml"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// validateOpenAPIDocument 让文档库完整检查 OpenAPI 结构与引用。需要精确十进制时，
// 默认值和示例在相同的原始文档位置交给实例校验器，避免由舍入后的边界决定组合分支。
func validateOpenAPIDocument(ctx context.Context, encoded []byte) error {
	var source map[string]any
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	if err := decoder.Decode(&source); err != nil {
		return err
	}
	needsExact := needsExactOpenAPINumbers(source)
	document, err := loadValidationDocument(ctx, encoded, source, needsExact)
	if err != nil {
		return err
	}
	// 64 位上仅当已有浮点预筛命中时才可能发生计数损失；32 位还须识别能被浮点精确表示的宽计数。
	counts := (needsExact || strconv.IntSize == 32) && containsExactCount(source)
	if !needsExact && !counts {
		return validateNativeStructure(ctx, document)
	}
	plan := exactDocumentPlan{
		ctx: ctx, source: source, seen: make(map[exactDocumentVisit]bool), counts: counts,
		compilers: make(map[exactSchemaMode]*exactSchemaCompiler), schemaRisk: make(map[*openapi3.Schema]bool),
	}
	if err := plan.collect(document); err != nil {
		return err
	}
	if !plan.precise {
		return validateNativeStructure(ctx, document)
	}
	plan.mute(true)
	structure := document.Validate(ctx, openapi3.EnableMultiError())
	if structure != nil {
		skipped := skippedDocumentPaths(structure)
		for _, group := range plan.groups {
			if skipped[group.path] {
				group.checks = nil
				continue
			}
			validate := func() error {
				return group.owner.Validate(ctx, openapi3.IsOpenAPI31OrLater(), openapi3.EnableMultiError())
			}
			if validate() != nil {
				// 在已知结构错误的成员中，只有错误之前的位置可能运行回调。
				stop := sort.Search(len(group.checks), func(i int) bool {
					return !group.checks[i].reachable(validate)
				})
				group.checks = group.checks[:stop]
			}
		}
	}
	plan.mute(false)
	var replacements []func()
	reports := make(map[*openapi3.Origin]error)
	for _, group := range plan.groups {
		for _, check := range group.checks {
			if err := plan.validate(ctx, check); err != nil {
				err = fmt.Errorf("%s: %w", check.name, err)
				// 让原库在实际参数或组件处包装错误，并按同一次遍历的顺序聚合兄弟成员。
				replacements = append(replacements, func() { check.report(reports, err) })
				break
			}
		}
	}
	if len(replacements) != 0 {
		plan.mute(true)
		for _, replace := range replacements {
			replace()
		}
		structure = document.Validate(ctx, openapi3.EnableMultiError())
		attachSampleReports(structure, reports)
	}
	return structure
}

func loadValidationDocument(ctx context.Context, encoded []byte, source map[string]any, needsExact bool) (*openapi3.T, error) {
	loader := openapi3.NewLoader()
	loader.Context = ctx
	if !needsExact {
		return loader.LoadFromData(encoded)
	}
	projection, counts, err := projectInlineCounts[openapi3.T](source)
	if err != nil {
		return nil, err
	}
	projection, changed := loadableOpenAPINumbers(projection)
	original := encoded
	if changed || len(counts) != 0 {
		if encoded, err = json.Marshal(projection); err != nil {
			return nil, err
		}
	}
	if len(counts) == 0 {
		document, err := loader.LoadFromData(encoded)
		if err != nil {
			return nil, err
		}
		snapshotRestorer{bounds: true}.restore(reflect.ValueOf(document).Elem(), source)
		return document, nil
	}
	// 注册表输出 JSON。先恢复被投影的计数，再让同一加载器解析引用，引用到的子树也能读到原值。
	var document openapi3.T
	if jsonErr := json.Unmarshal(encoded, &document); jsonErr != nil {
		// 复用加载器的 YAML 兼容解码与默认的无来源设置。两条路径都须先恢复计数，
		// 否则引用的同级关键字触发浅复制时，会把临时下限写入独立的 Schema。
		if _, err := yaml.Unmarshal(encoded, &document, yaml.DecodeOpts{DisableTimestamps: true}); err != nil {
			// 结构错误的组合诊断逐字交还原生加载器；投影只改写计数与越界数字，
			// 原始数据的结构错误与其一致，且保留原文的行号定位。
			if _, nativeErr := loader.LoadFromData(original); nativeErr != nil {
				return nil, nativeErr
			}
			return nil, fmt.Errorf("failed to unmarshal data: json error: %v, yaml error: %v", jsonErr, err)
		}
	}
	snapshotRestorer{counts: counts, bounds: true}.restore(reflect.ValueOf(&document).Elem(), source)
	if err := loader.ResolveRefsIn(&document, nil); err != nil {
		return nil, err
	}
	return &document, nil
}

// 高位整数既要保留导出文本，也要交给整数格式回调；float64 的最短文本可能掩盖实际整数舍入。
const firstFloat64IntegerWithGaps = 1 << 53

func needsExactOpenAPINumbers(value any) bool {
	switch v := value.(type) {
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return true
		}
		return math.Abs(f) >= firstFloat64IntegerWithGaps || !numberRoundTrips(v, f)
	case map[string]any:
		for _, child := range v {
			if needsExactOpenAPINumbers(child) {
				return true
			}
		}
	case []any:
		for _, child := range v {
			if needsExactOpenAPINumbers(child) {
				return true
			}
		}
	}
	return false
}

type exactSchemaMode struct {
	direction string
	legacy    bool
	root      string
}

type exactInstanceCheck struct {
	schema    *openapi3.Schema
	location  wireLocation
	value     any
	name      string
	direction string
	native    bool
	example   *openapi3.ExampleRef
	exactSampleSite
}

type exactSampleSite struct {
	reachable func(func() error) bool
	report    func(map[*openapi3.Origin]error, error)
}

type exactDocumentPlan struct {
	ctx          context.Context
	source       map[string]any
	seen         map[exactDocumentVisit]bool
	muteSamples  []func(bool)
	precise      bool
	counts       bool
	groups       []*exactSampleGroup
	group        *exactSampleGroup
	path         string
	schemaRoot   *openapi3.SchemaRef
	schemaSeen   map[*openapi3.Schema]bool
	compilers    map[exactSchemaMode]*exactSchemaCompiler
	schemaRisk   map[*openapi3.Schema]bool
	resources    []string
	legacySource map[string]any
	numbers      exactNumberScope
}

// 独立成员可以同时报告错误，一个成员的校验在首个失败的样本处停止。
type exactSampleGroup struct {
	owner  exactGroupOwner
	checks []exactInstanceCheck
	path   string
}

type exactGroupOwner interface {
	Validate(context.Context, ...openapi3.ValidationOption) error
}

func (p *exactDocumentPlan) validate(ctx context.Context, check exactInstanceCheck) error {
	if check.example != nil {
		if err := check.example.Validate(ctx, openapi3.IsOpenAPI31OrLater()); err != nil {
			return err
		}
	}
	if check.native {
		opts := []openapi3.SchemaValidationOption{openapi3.MultiErrors(), openapi3.EnableJSONSchema2020()}
		switch check.direction {
		case "request":
			opts = append(opts, openapi3.VisitAsRequest())
		case "response":
			opts = append(opts, openapi3.VisitAsResponse())
		}
		return check.schema.VisitJSON(check.value, opts...)
	}
	modern := requiresDraft2020(check.schema)
	legacy := hasInternalSchemaRef(check.location.value) && !modern
	schema, err := p.compile(check, legacy)
	if err != nil && !legacy && p.canUseLegacyCompiler(check, err, modern) {
		// 旧库对未实现的方言和编译限制使用 OpenAPI 访值规则；只重试编译，业务校验只运行一次。
		if modern {
			compiler, target, fallbackErr := p.fallbackWithLegacyKeywords(check)
			if fallbackErr != nil {
				return fallbackErr
			}
			schema, err = compiler.Compile(target)
		} else {
			schema, err = p.compile(check, true)
		}
	}
	if err != nil {
		return err
	}
	if containsUnsupportedExactNumber(check.value) {
		return errExactNumberRange
	}
	return p.numbers.validate(schema, check.value)
}

func (p *exactDocumentPlan) canUseLegacyCompiler(check exactInstanceCheck, err error, modern bool) bool {
	if _, ok := errors.AsType[*jsonschema.JSONPointerNotFoundError](err); ok && modern {
		return false
	}
	if unavailable, ok := errors.AsType[*jsonschema.LoadURLError](err); ok {
		// 只有本次实际编译资源中的方言可以回退，其他组件不能授权忽略一个未加载的引用。
		compiler := p.compilers[exactSchemaMode{direction: check.direction, root: check.location.pointer}]
		return compiler != nil && declaresSchemaDialect(compiler.document, unavailable.URL)
	}
	return true
}

func (p *exactDocumentPlan) compile(check exactInstanceCheck, legacy bool) (*exactCompiledSchema, error) {
	mode := exactSchemaMode{direction: check.direction, legacy: legacy}
	target := exactOpenAPIDocumentURL
	if legacy {
		target += (&url.URL{Fragment: check.location.pointer}).String()
	} else {
		// 每个实际校验的 Schema 都是独立资源；同名动态锚只在当前资源的作用域中可见。
		mode.root = check.location.pointer
	}
	compiler := p.compilers[mode]
	if compiler == nil {
		var source any
		var err error
		if legacy {
			source = p.legacyCompilerSource()
		} else {
			source, err = p.instanceSchemaResource(check.location.value)
			if err != nil {
				return nil, err
			}
		}
		compiler, err = newExactSchemaCompiler(source, mode.direction, legacy, &p.numbers)
		if err != nil {
			return nil, err
		}
		p.compilers[mode] = compiler
	}
	return compiler.Compile(target)
}

// 旧访值器按 OpenAPI 文档解析引用，忽略子 Schema 自己的资源标识和方言声明。
func (p *exactDocumentPlan) legacyCompilerSource() map[string]any {
	if len(p.resources) == 0 {
		return p.source
	}
	if p.legacySource != nil {
		return p.legacySource
	}
	p.legacySource = cloneSchemaWire(p.source).(map[string]any)
	root := wireLocation{value: p.legacySource}
	for _, pointer := range p.resources {
		object := schemaObject(root.atPointer(pointer).value)
		delete(object, "$id")
		delete(object, "$schema")
	}
	return p.legacySource
}

// 示例本身或它能观察到的数值断言存在精度损失时才交接；同份文档中无关的实例及其业务回调沿用原校验器。
func (p *exactDocumentPlan) needsExactInstance(schema *openapi3.Schema, loc wireLocation, value any) bool {
	if needsExactOpenAPINumbers(value) {
		return true
	}
	if p.counts && p.hasApplicableCount(loc, value) {
		return true
	}
	if !hasInstanceNumber(value) {
		return false
	}
	if known, ok := p.schemaRisk[schema]; ok {
		return known
	}
	risk := p.anySchema(schemaObject(loc.value), make(map[string]bool), hasRiskyNumberKeyword)
	p.schemaRisk[schema] = risk
	return risk
}

func hasInstanceNumber(value any) bool {
	switch v := value.(type) {
	case json.Number:
		return true
	case map[string]any:
		for _, child := range v {
			if hasInstanceNumber(child) {
				return true
			}
		}
	case []any:
		for _, child := range v {
			if hasInstanceNumber(child) {
				return true
			}
		}
	}
	return false
}

func hasRiskyNumberKeyword(schema map[string]any) bool {
	if schema["$dynamicRef"] != nil || schema["$recursiveRef"] != nil {
		// 动态目标由编译器根据资源作用域选择，不能仅凭当前静态位置排除数值断言。
		return true
	}
	for _, keyword := range []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf", "enum", "const"} {
		if needsExactOpenAPINumbers(schema[keyword]) {
			return true
		}
	}
	return false
}

func (p *exactDocumentPlan) anySchema(schema map[string]any, seen map[string]bool, match func(map[string]any) bool) bool {
	if schema == nil {
		return false
	}
	if match(schema) {
		return true
	}
	if ref, ok := schema["$ref"].(string); ok && !seen[ref] {
		seen[ref] = true
		if target, err := p.dereference(wireLocation{value: schema}); err == nil && p.anySchema(schemaObject(target.value), seen, match) {
			return true
		}
	}
	found := false
	visitSchemaChildren(schema, func(child any) {
		if !found {
			found = p.anySchema(schemaObject(child), seen, match)
		}
	})
	return found
}

// 与固定文档库的引用兼容路径相同，是否使用旧版 OpenAPI 注解行为只取决于本次实例的 Schema。
func hasInternalSchemaRef(value any) bool {
	switch v := value.(type) {
	case map[string]any:
		if ref, ok := v["$ref"].(string); ok && strings.HasPrefix(ref, "#/components/schemas/") {
			return true
		}
		for _, child := range v {
			if hasInternalSchemaRef(child) {
				return true
			}
		}
	case []any:
		for _, child := range v {
			if hasInternalSchemaRef(child) {
				return true
			}
		}
	}
	return false
}

func requiresDraft2020(schema *openapi3.Schema) bool {
	found := false
	_ = openapi3.NewSchemaRef("", schema).WalkSubtree(func(_ string, ref *openapi3.SchemaRef) error {
		s := ref.Value
		if s.Const != nil || len(s.PrefixItems) > 0 || s.Contains != nil || len(s.PatternProperties) > 0 ||
			len(s.DependentSchemas) > 0 || s.PropertyNames != nil || s.UnevaluatedItems.Has != nil ||
			s.UnevaluatedItems.Schema != nil || s.UnevaluatedProperties.Has != nil || s.UnevaluatedProperties.Schema != nil ||
			s.If != nil || s.Then != nil || s.Else != nil || len(s.DependentRequired) > 0 || len(s.Defs) > 0 || s.ContentSchema != nil {
			found = true
			return openapi3.SkipSubtree
		}
		return nil
	})
	return found
}
