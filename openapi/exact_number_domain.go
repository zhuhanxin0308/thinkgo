package openapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

var errExactNumberRange = errors.New("数字超出精确校验器可表示的范围")

// 同一份私有文档的各次实例校验顺序执行。只有当前校验主动标记的数值错误会在这里归还；
// 业务回调的 panic（含 nil）和 Goexit 保持自己的展开过程。
type exactNumberScope struct{ failure error }

func (scope *exactNumberScope) validate(schema interface{ Validate(any) error }, value any) (err error) {
	defer func() {
		if scope.failure != nil {
			err = scope.failure
			scope.failure = nil
			if cause := recover(); cause != scope {
				panic(cause)
			}
		}
	}()
	return schema.Validate(value)
}

func (scope *exactNumberScope) stop(keyword string, previous error) {
	// 数值不可读不能用作 if 的假值，也不能被 not 或其他候选分支解释为普通不匹配。
	scope.failure = fmt.Errorf("%w：%s", errExactNumberRange, keyword)
	// 纯布尔匹配不会构造诊断。完整校验已报告的同级引用错误仍须交还调用方。
	if failure, ok := previous.(*jsonschema.ValidationError); ok && failure.ErrorKind != nil {
		scope.failure = errors.Join(previous, scope.failure)
	}
	panic(scope)
}

// 来源均已通过 JSON 解码。普通十进制整数没有分母或指数；其他字面量沿用后端实际使用的有理数解析。
func unsupportedExactNumber(n json.Number) bool {
	if !strings.ContainsAny(n.String(), ".eE") {
		return false
	}
	return exactSchemaRational(n) == nil
}

func containsUnsupportedExactNumber(value any) bool {
	switch v := value.(type) {
	case json.Number:
		return unsupportedExactNumber(v)
	case []any:
		for _, child := range v {
			if containsUnsupportedExactNumber(child) {
				return true
			}
		}
	case map[string]any:
		for _, child := range v {
			if containsUnsupportedExactNumber(child) {
				return true
			}
		}
	}
	return false
}

// 只有被数值投影复制的对象需要另找来源，后端内置元 Schema 与其他资源仍读取自身。
type exactCompilerSources map[uintptr]map[string]any

func (sources exactCompilerSources) original(object map[string]any) map[string]any {
	if len(sources) != 0 {
		if original := sources[reflect.ValueOf(object).Pointer()]; original != nil {
			return original
		}
	}
	return object
}

// 元 Schema 本身也可能比较或散列数字。私有编译视图先隔离它不能读取的字面量；
// 编译回调只在后端真正选中的 Schema 位置检查原断言，业务扩展和其他组件无权触发拒绝。
func exactNumberCompilerInput(document any, observe func(*jsonschema.Schema, []string)) (any, *jsonschema.Vocabulary, exactCompilerSources) {
	if !containsUnsupportedExactNumber(document) {
		return document, nil, nil
	}
	// 旧方言的元 Schema 会检查未引用定义内的枚举唯一性。给不同数值保留不同替身，
	// 并与文档中原有数字避开，保证此处不会制造或消除重复项。
	values := make(map[string]json.Number)
	unreadable := make(map[json.Number]bool)
	projectOpenAPINumbers(document, func(n json.Number) (any, bool) {
		if unsupportedExactNumber(n) {
			unreadable[n] = true
		} else {
			values[canonicalDecimal(n.String())] = n
		}
		return n, false
	}, nil)
	originals := make(exactCompilerSources)
	next := 0
	projected, _ := projectOpenAPINumbers(document, func(n json.Number) (any, bool) {
		if !unreadable[n] {
			return n, false
		}
		key := canonicalDecimal(n.String())
		if replacement, ok := values[key]; ok {
			return replacement, true
		}
		if key == "0" {
			return json.Number("0"), true
		}
		_, power, _ := strings.Cut(key, "e")
		for {
			next++
			text := strconv.Itoa(next)
			if strings.HasPrefix(key, "-") {
				text = "-" + text
			}
			if strings.HasPrefix(power, "-") {
				text += ".5"
			}
			if _, exists := values[canonicalDecimal(text)]; !exists {
				replacement := json.Number(text)
				values[key] = replacement
				return replacement, true
			}
		}
	}, func(projected, original map[string]any) {
		originals[reflect.ValueOf(projected).Pointer()] = original
	})
	// 用原生编译队列识别真正的断言及其方言；同名属性、资源、引用和动态锚不需另写解析器。
	return projected, &jsonschema.Vocabulary{
		URL: "urn:thinkgo:exact-number-domain",
		Compile: func(ctx *jsonschema.CompilerContext, object map[string]any) (jsonschema.SchemaExt, error) {
			original := originals[reflect.ValueOf(object).Pointer()]
			if original != nil {
				schema := ctx.Enqueue(nil)
				var invalid []string
				for _, field := range []struct {
					name   string
					active bool
				}{
					{"minimum", schema.Minimum != nil || schema.ExclusiveMinimum != nil},
					{"maximum", schema.Maximum != nil || schema.ExclusiveMaximum != nil},
					{"exclusiveMinimum", schema.ExclusiveMinimum != nil}, {"exclusiveMaximum", schema.ExclusiveMaximum != nil},
					{"multipleOf", schema.MultipleOf != nil}, {"enum", schema.Enum != nil}, {"const", schema.Const != nil},
				} {
					if field.active && containsUnsupportedExactNumber(original[field.name]) {
						invalid = append(invalid, field.name)
					}
				}
				if len(invalid) != 0 {
					observe(schema, invalid)
				}
			}
			return nil, nil
		},
	}, originals
}

// 编译器会预热资源与其全部动态锚。保留其原有图和私有元数据，直到实例真正到达
// 不可读取的规则才停止，未引用的锚不能影响其他实例。格式仍在类型规则之前执行。
func (scope *exactNumberScope) guard(schema *jsonschema.Schema, invalid []string) {
	var early, number string
	for _, keyword := range invalid {
		switch keyword {
		case "const":
			early = keyword
			schema.Const, schema.Enum = nil, nil
		case "enum":
			early = keyword
			schema.Enum = nil
		default:
			number = keyword
		}
	}
	checkType := func(value any, previous error) {
		if _, numeric := value.(json.Number); numeric && number != "" {
			scope.stop(number, previous)
		}
	}
	if schema.Ref != nil && early == "" {
		// 标准校验会先访问同一节点的普通引用，然后才比较该类型的边界。
		// 老方言遇到普通引用后直接返回，不会使用同级的类型约束。
		if schema.DraftVersion >= 2019 {
			wrapExactNumberReference(schema, checkType)
		}
		return
	}
	prior := schema.Format
	format := &jsonschema.Format{}
	if prior != nil {
		format.Name = prior.Name
	}
	format.Validate = func(value any) error {
		if early != "" {
			scope.stop(early, nil)
		}
		if prior != nil {
			if err := prior.Validate(value); err != nil {
				return err
			}
		}
		checkType(value, nil)
		return nil
	}
	schema.Format = format
}

type exactNumberReference struct {
	target *jsonschema.Schema
	after  func(any, error)
}

func (rule exactNumberReference) Validate(ctx *jsonschema.ValidatorContext, value any) {
	err := ctx.Validate(rule.target, value, nil)
	rule.after(value, err)
	ctx.AddErr(err)
}

func wrapExactNumberReference(owner *jsonschema.Schema, after func(any, error)) {
	// 桥仍处在发起引用的资源中。保留编译器管理的私有作用域与已评价状态，只清空
	// 导出的规则；被引用对象保持原位置，递归、动态锚和错误位置继续通过原调用栈传播。
	bridge := *owner
	fields := reflect.ValueOf(&bridge).Elem()
	for i := range fields.NumField() {
		if field := fields.Field(i); field.CanSet() {
			field.SetZero()
		}
	}
	bridge.Location = owner.Ref.Location
	bridge.DraftVersion = owner.DraftVersion
	bridge.Extensions = []jsonschema.SchemaExt{exactNumberReference{target: owner.Ref, after: after}}
	owner.Ref = &bridge
}
