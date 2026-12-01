package openapi

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

// NULL 的短路属于旧实例访问器的公开行为，精确数字不能同时改变同一对象中的其它字段。
func TestExactSchemaBridgeKeepsLegacyNullBranches(t *testing.T) {
	const document = `{"components":{"schemas":{
		"Empty":{},
		"Explicit":{"type":["null","string"],"not":{"type":"null"}},
		"Alias":{"$ref":"#/components/schemas/Explicit"},
		"One":{"type":"object","oneOf":[{"type":"null"},{"type":"integer"}]},
		"Any":{"type":"object","anyOf":[{"type":"null"},{"type":"integer"}]},
		"All":{"type":"object","allOf":[{"type":"null"}]},
		"NoBranch":{"anyOf":[{"type":"integer"},{"type":"string"}]},
		"Not":{"type":"object","not":{"type":"null"},"allOf":[{"type":"null"}]},
		"Always":true,"Never":false
	}}}`
	compiler := exactBridgeTestCompiler(t, document, "", true)
	for _, test := range []struct {
		name  string
		valid bool
	}{
		{"Empty", false}, {"Explicit", true}, {"Alias", true},
		{"One", true}, {"Any", true}, {"All", true},
		{"NoBranch", false}, {"Not", false}, {"Always", true}, {"Never", false},
	} {
		schema := exactBridgeTestSchema(t, compiler, "/components/schemas/"+test.name)
		if err := schema.Validate(nil); (err == nil) != test.valid {
			t.Errorf("%s(null)：%v", test.name, err)
		}
	}
	if err := exactBridgeTestSchema(t, compiler, "/components/schemas/Explicit").Validate("保留字符串"); err != nil {
		t.Fatal(err)
	}
	if err := exactBridgeTestSchema(t, compiler, "/components/schemas/Empty").Validate("普通非空值"); err != nil {
		t.Fatal(err)
	}
}

func TestExactSchemaBridgeLegacyIntegerUnionFormats(t *testing.T) {
	const format = "thinkgo-bridge-union"
	var received []int64
	openapi3.DefineIntegerFormatValidator(format, openapi3.NewCallbackValidator(func(value int64) error {
		received = append(received, value)
		return nil
	}))
	t.Cleanup(func() { delete(openapi3.SchemaIntegerFormats, format) })
	for _, types := range []string{`["integer","null"]`, `["integer","string"]`, `["integer","boolean"]`} {
		document := strings.ReplaceAll(`{"components":{"schemas":{"Value":{"type":TYPES,"format":"thinkgo-bridge-union"}}}}`, "TYPES", types)
		schema := exactBridgeTestSchema(t, exactBridgeTestCompiler(t, document, "", true), "/components/schemas/Value")
		received = nil
		if err := schema.Validate(json.Number("9007199254740993")); err != nil || !reflect.DeepEqual(received, []int64{9007199254740993}) {
			t.Errorf("类型 %s 的整数格式失配：%v %v", types, received, err)
		}
	}
}
