package openapi

import (
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// 编译入口使用完整文档，属性引用与根 Schema 共用同一份精确数字。
func exactBridgeTestCompiler(t *testing.T, document, direction string, legacy bool) *exactSchemaCompiler {
	t.Helper()
	value, err := jsonschema.UnmarshalJSON(strings.NewReader(document))
	if err != nil {
		t.Fatal(err)
	}
	compiler, err := newExactSchemaCompiler(value.(map[string]any), direction, legacy, &exactNumberScope{})
	if err != nil {
		t.Fatal(err)
	}
	return compiler
}

func exactBridgeTestSchema(t *testing.T, compiler *exactSchemaCompiler, pointer string) *exactCompiledSchema {
	t.Helper()
	schema, err := compiler.Compile(exactOpenAPIDocumentURL + (&url.URL{Fragment: pointer}).String())
	if err != nil {
		t.Fatal(err)
	}
	return schema
}

func exactBridgeTestValue(t *testing.T, source string) any {
	t.Helper()
	value, err := jsonschema.UnmarshalJSON(strings.NewReader(source))
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func TestExactSchemaBridgeNumericBranches(t *testing.T) {
	const document = `{"components":{"schemas":{
		"Amount":{"type":"number","minimum":9007199254740993,"exclusiveMaximum":9007199254740995},
		"Referenced":{"$ref":"#/components/schemas/Amount"},
		"Huge":{"type":"number","minimum":1e-8192,"maximum":1e8192},
		"Choice":{"oneOf":[{"type":"number","maximum":9007199254740992},{"type":"number","minimum":9007199254740993}]},
		"Conditional":{"if":{"minimum":9007199254740993},"then":{"maximum":9007199254740993},"else":{"maximum":9007199254740992}},
		"Fraction":{"type":"number","multipleOf":0.0000000000000000001}
	}}}`
	for _, legacy := range []bool{false, true} {
		compiler := exactBridgeTestCompiler(t, document, "", legacy)
		for _, test := range []struct {
			name, value string
			valid       bool
		}{
			{"Referenced", "9007199254740992", false},
			{"Referenced", "9007199254740993", true},
			{"Referenced", "9007199254740994", true},
			{"Referenced", "9007199254740995", false},
			{"Huge", "1e8192", true},
			{"Huge", "1e-8192", true},
			{"Huge", "0", false},
			{"Choice", "9007199254740993", true},
			{"Choice", "9007199254740992.5", false},
			{"Conditional", "9007199254740993", true},
			{"Conditional", "9007199254740994", false},
			{"Fraction", "0.0000000000000000002", true},
			{"Fraction", "0.00000000000000000021", false},
		} {
			schema := exactBridgeTestSchema(t, compiler, "/components/schemas/"+test.name)
			if err := schema.Validate(json.Number(test.value)); (err == nil) != test.valid {
				t.Errorf("legacy=%v %s(%s)：%v", legacy, test.name, test.value, err)
			}
		}
	}
}

func TestExactSchemaBridgeIntegerFormats(t *testing.T) {
	const format = "thinkgo-bridge-integer"
	var received []int64
	openapi3.DefineIntegerFormatValidator(format, openapi3.NewCallbackValidator(func(value int64) error {
		received = append(received, value)
		if value%2 == 0 {
			return errors.New("只接纳奇数")
		}
		return nil
	}))
	t.Cleanup(func() { delete(openapi3.SchemaIntegerFormats, format) })
	const document = `{"components":{"schemas":{"Amount":{"type":"integer","format":"thinkgo-bridge-integer","minimum":9007199254740991}}}}`
	for _, legacy := range []bool{false, true} {
		schema := exactBridgeTestSchema(t, exactBridgeTestCompiler(t, document, "", legacy), "/components/schemas/Amount")
		received = nil
		if err := schema.Validate(json.Number("9007199254740993")); err != nil || !reflect.DeepEqual(received, []int64{9007199254740993}) {
			t.Fatalf("legacy=%v 精确奇数回调=%v，错误=%v", legacy, received, err)
		}
		received = nil
		if err := schema.Validate(json.Number("9223372036854775807")); err != nil || !reflect.DeepEqual(received, []int64{math.MaxInt64}) {
			t.Fatalf("legacy=%v int64 最大值回调=%v，错误=%v", legacy, received, err)
		}
		for _, value := range []string{"9007199254740992", "9223372036854775808", "1e400"} {
			if err := schema.Validate(json.Number(value)); err == nil {
				t.Fatalf("legacy=%v 错误接纳 %s", legacy, value)
			}
		}
	}
}

func TestExactSchemaBridgeFormatSelectionAndFiniteDomain(t *testing.T) {
	const format = "thinkgo-bridge-shared"
	var integers []int64
	var numbers []float64
	openapi3.DefineIntegerFormatValidator(format, openapi3.NewCallbackValidator(func(value int64) error {
		integers = append(integers, value)
		return nil
	}))
	openapi3.DefineNumberFormatValidator(format, openapi3.NewCallbackValidator(func(value float64) error {
		numbers = append(numbers, value)
		return nil
	}))
	t.Cleanup(func() {
		delete(openapi3.SchemaIntegerFormats, format)
		delete(openapi3.SchemaNumberFormats, format)
	})
	const document = `{"components":{"schemas":{
		"Number":{"type":"number","format":"thinkgo-bridge-shared"},
		"Integer":{"type":"integer","format":"thinkgo-bridge-shared"},
		"Unknown":{"type":"number","format":"unregistered-bridge-format"}
	}}}`
	for _, legacy := range []bool{false, true} {
		compiler := exactBridgeTestCompiler(t, document, "", legacy)
		integers, numbers = nil, nil
		schema := exactBridgeTestSchema(t, compiler, "/components/schemas/Number")
		if err := schema.Validate(json.Number("9007199254740993")); err != nil {
			t.Fatal(err)
		}
		if legacy {
			if len(integers) != 0 || !reflect.DeepEqual(numbers, []float64{9007199254740992}) {
				t.Fatalf("旧 number 格式被改派：整数=%v 浮点=%v", integers, numbers)
			}
		} else if len(numbers) != 0 || !reflect.DeepEqual(integers, []int64{9007199254740993}) {
			t.Fatalf("现代整数格式未收到精确值：整数=%v 浮点=%v", integers, numbers)
		}
		integers, numbers = nil, nil
		if err := schema.Validate(json.Number("1.5")); err != nil || !reflect.DeepEqual(numbers, []float64{1.5}) || len(integers) != 0 {
			t.Fatalf("小数格式：整数=%v 浮点=%v 错误=%v", integers, numbers, err)
		}
		integers, numbers = nil, nil
		if err := schema.Validate(json.Number("1e400")); err == nil || len(integers) != 0 || len(numbers) != 0 {
			t.Fatalf("越界格式不应收到 Inf 或截断值：%v %v %v", integers, numbers, err)
		}
		unknown := exactBridgeTestSchema(t, compiler, "/components/schemas/Unknown")
		if err := unknown.Validate(json.Number("1e8192")); err != nil {
			t.Fatalf("未注册的格式不应收窄合法数域：%v", err)
		}
	}
}

func TestExactSchemaBridgeLegacyUniqueChecker(t *testing.T) {
	const document = `{"components":{"schemas":{"Samples":{"type":"array","uniqueItems":true,"items":{"type":"integer","minimum":9007199254740992}}}}}`
	value := exactBridgeTestValue(t, `[9007199254740992,9007199254740993]`)
	legacy := exactBridgeTestCompiler(t, document, "", true)
	schema := exactBridgeTestSchema(t, legacy, "/components/schemas/Samples")
	openapi3.RegisterArrayUniqueItemsChecker(nil)
	t.Cleanup(func() { openapi3.RegisterArrayUniqueItemsChecker(nil) })
	if err := schema.Validate(value); err == nil {
		t.Fatal("旧默认判重的浮点输入契约被意外切换")
	}
	var calls int
	openapi3.RegisterArrayUniqueItemsChecker(func(items []any) bool {
		calls++
		if _, ok := items[0].(float64); !ok {
			t.Fatalf("既有判重收到 %T", items[0])
		}
		if items[0] != items[1] {
			t.Fatalf("旧判重输入被改变：%v", items)
		}
		items[0] = "业务钩子修改自己的视图"
		return true
	})
	for range 2 {
		// 再次编译同一个缓存对象也不能叠加业务回调。
		schema = exactBridgeTestSchema(t, legacy, "/components/schemas/Samples")
		if err := schema.Validate(value); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 || value.([]any)[0] != json.Number("9007199254740992") {
		t.Fatalf("回调次数或调用方快照被改变：%d %v", calls, value)
	}
	modern := exactBridgeTestSchema(t, exactBridgeTestCompiler(t, document, "", false), "/components/schemas/Samples")
	if err := modern.Validate(value); err != nil || calls != 2 {
		t.Fatalf("现代标准判重被旧钩子接管：%d %v", calls, err)
	}
}

func TestExactSchemaBridgeLegacyUniqueInsidePreciseChoice(t *testing.T) {
	const document = `{"components":{"schemas":{"Choice":{"oneOf":[
		{"type":"array","uniqueItems":true,"items":{"type":"number","minimum":9007199254740993}},
		{"type":"number","maximum":9007199254740992}
	]}}}}`
	var calls int
	openapi3.RegisterArrayUniqueItemsChecker(func([]any) bool { calls++; return true })
	t.Cleanup(func() { openapi3.RegisterArrayUniqueItemsChecker(nil) })
	schema := exactBridgeTestSchema(t, exactBridgeTestCompiler(t, document, "", true), "/components/schemas/Choice")
	if err := schema.Validate(exactBridgeTestValue(t, `[9007199254740993,9007199254740993]`)); err != nil || calls != 1 {
		t.Fatalf("判重与精确分支未在同一次校验中组合：调用=%d 错误=%v", calls, err)
	}
	if err := schema.Validate(exactBridgeTestValue(t, `[9007199254740992]`)); err == nil {
		t.Fatal("旧钩子的成功结果掩盖了精确下界")
	}
}

func TestExactSchemaBridgeLegacyDiscriminator(t *testing.T) {
	const document = `{"components":{"schemas":{
		"Dog":{"type":"object","properties":{"amount":{"type":"integer","minimum":9007199254740993}}},
		"Cat":{"type":"object"},
		"Pet":{"oneOf":[{"$ref":"#/components/schemas/Dog"},{"$ref":"#/components/schemas/Cat"}],"discriminator":{"propertyName":"kind","mapping":{"dog":"Dog","cat":"#/components/schemas/Cat"}}},
		"AnyPet":{"anyOf":[{"$ref":"#/components/schemas/Dog"},{"$ref":"#/components/schemas/Cat"}],"discriminator":{"propertyName":"kind","mapping":{"dog":"Dog","cat":"#/components/schemas/Cat"}}}
	}}}`
	compiler := exactBridgeTestCompiler(t, document, "", true)
	for _, name := range []string{"Pet", "AnyPet"} {
		schema := exactBridgeTestSchema(t, compiler, "/components/schemas/"+name)
		for _, test := range []struct {
			value string
			valid bool
		}{
			{`{"kind":"dog","amount":9007199254740993}`, true},
			{`{"kind":"dog","amount":9007199254740992}`, false},
			{`{"kind":"cat","amount":9007199254740992}`, true},
			{`{"kind":"missing"}`, false},
			{`{"kind":1}`, false},
			{`{}`, false},
		} {
			if err := schema.Validate(exactBridgeTestValue(t, test.value)); (err == nil) != test.valid {
				t.Errorf("%s %s：%v", name, test.value, err)
			}
		}
	}
	modern := exactBridgeTestSchema(t, exactBridgeTestCompiler(t, document, "", false), "/components/schemas/Pet")
	if err := modern.Validate(exactBridgeTestValue(t, `{"kind":"dog","amount":9007199254740993}`)); err == nil {
		t.Fatal("现代 oneOf 不应被旧 discriminator 隐式改变")
	}
}

func TestExactSchemaBridgeLegacyDirection(t *testing.T) {
	const document = `{"components":{"schemas":{
		"Identifier":{"type":["integer","null"],"readOnly":true,"minimum":9007199254740993},
		"Payload":{"type":"object","properties":{"id":{"$ref":"#/components/schemas/Identifier"},"secret":{"type":["string","null"],"writeOnly":true},"amount":{"type":"integer","minimum":9007199254740993}},"required":["id","secret","amount"]}
	}}}`
	for _, test := range []struct {
		direction, value string
		valid            bool
	}{
		{"request", `{"secret":"s","amount":9007199254740993}`, true},
		{"request", `{"id":9007199254740993,"secret":"s","amount":9007199254740993}`, false},
		{"request", `{"id":null,"secret":"s","amount":9007199254740993}`, true},
		{"request", `{"amount":9007199254740993}`, false},
		{"response", `{"id":9007199254740993,"amount":9007199254740993}`, true},
		{"response", `{"id":9007199254740993,"secret":"s","amount":9007199254740993}`, false},
		{"response", `{"id":9007199254740993,"secret":null,"amount":9007199254740993}`, true},
		{"", `{"id":9007199254740993,"amount":9007199254740993}`, false},
	} {
		schema := exactBridgeTestSchema(t, exactBridgeTestCompiler(t, document, test.direction, true), "/components/schemas/Payload")
		if err := schema.Validate(exactBridgeTestValue(t, test.value)); (err == nil) != test.valid {
			t.Errorf("%s %s：%v", test.direction, test.value, err)
		}
	}
}

func TestExactSchemaBridgePatternReferencesAndSnapshot(t *testing.T) {
	const document = `{"components":{"schemas":{
		"a/b~c":{"type":"string","pattern":"^\\u4E00+$","format":"unregistered-bridge-format"},
		"Root":{"$ref":"#/components/schemas/a~1b~0c"},
		"Literal":{"default":{"format":"email","minimum":9007199254740993}}
	}}}`
	source := exactBridgeTestValue(t, document).(map[string]any)
	before, err := json.Marshal(source)
	if err != nil {
		t.Fatal(err)
	}
	compiler, err := newExactSchemaCompiler(source, "", true, &exactNumberScope{})
	if err != nil {
		t.Fatal(err)
	}
	schema := exactBridgeTestSchema(t, compiler, "/components/schemas/Root")
	if err := schema.Validate("一一"); err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate("二"); err == nil {
		t.Fatal("Unicode 正则被忽略")
	}
	after, err := json.Marshal(source)
	if err != nil || string(before) != string(after) {
		t.Fatalf("编译改变了原始文档：%v", err)
	}
}

func TestExactSchemaBridgeModernUnevaluatedProperties(t *testing.T) {
	const document = `{"components":{"schemas":{"Root":{
		"type":"object","if":{"properties":{"amount":{"minimum":9007199254740993}},"required":["amount"]},
		"then":{"properties":{"large":{"type":"boolean"}}},"else":{"properties":{"small":{"type":"boolean"}}},
		"unevaluatedProperties":false
	}}}}`
	schema := exactBridgeTestSchema(t, exactBridgeTestCompiler(t, document, "", false), "/components/schemas/Root")
	for _, test := range []struct {
		value string
		valid bool
	}{
		{`{"amount":9007199254740993,"large":true}`, true},
		{`{"amount":9007199254740993,"small":true}`, false},
		{`{"small":true}`, true},
		{`{"large":true}`, false},
	} {
		if err := schema.Validate(exactBridgeTestValue(t, test.value)); (err == nil) != test.valid {
			t.Errorf("%s：%v", test.value, err)
		}
	}
}

func TestExactSchemaBridgeRejectsExternalResources(t *testing.T) {
	const document = `{"components":{"schemas":{"Remote":{"$ref":"file:///etc/passwd"}}}}`
	compiler := exactBridgeTestCompiler(t, document, "", false)
	if _, err := compiler.Compile(exactOpenAPIDocumentURL + "#/components/schemas/Remote"); err == nil {
		t.Fatal("精确编译器不应读取外部资源")
	}
}

// 普通费率沿用旧浮点合同，精确金额或因子仍按十进制整倍数判定，现代分支保持严格。
func TestExactSchemaBridgeMultipleOfPrecisionAndLegacyTolerance(t *testing.T) {
	const document = `{"components":{"schemas":{
		"Rate":{"type":"number","multipleOf":0.1},
		"PreciseFactor":{"type":"number","multipleOf":0.10000000000000000001}
	}}}`
	for _, legacy := range []bool{false, true} {
		compiler := exactBridgeTestCompiler(t, document, "", legacy)
		for _, test := range []struct {
			name, value string
			valid       bool
		}{
			{"Rate", "0.30000000000000004", legacy},
			{"Rate", "0.31", false},
			{"Rate", "9007199254740993", true},
			{"Rate", "9007199254740993.01", false},
			{"PreciseFactor", "0.3", false},
			{"PreciseFactor", "0.30000000000000000003", true},
		} {
			schema := exactBridgeTestSchema(t, compiler, "/components/schemas/"+test.name)
			if err := schema.Validate(exactBridgeTestValue(t, test.value)); (err == nil) != test.valid {
				t.Errorf("旧规则=%t，%s 数值%s：%v", legacy, test.name, test.value, err)
			}
		}
	}
}
