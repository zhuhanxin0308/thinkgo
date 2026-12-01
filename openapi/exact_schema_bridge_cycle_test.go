package openapi

import (
	"encoding/json"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

// 同值引用循环沿用旧访问器的保护，子对象递归仍须验证每层的真实数值。
func TestExactSchemaBridgeLegacyReferenceCycles(t *testing.T) {
	const document = `{"openapi":"3.1.0","info":{"title":"引用循环","version":"1"},"paths":{},"components":{"schemas":{
		"Amount":{"type":"integer","minimum":9007199254740993,"allOf":[{"$ref":"#/components/schemas/Amount"}]},
		"Choice":{"type":"integer","oneOf":[{"$ref":"#/components/schemas/Choice"},{"type":"integer","minimum":9007199254740993}]},
		"Never":{"type":"integer","not":{"$ref":"#/components/schemas/Never"}},
		"Node":{"type":["object","null"],"properties":{"amount":{"type":"integer","minimum":9007199254740993},"next":{"$ref":"#/components/schemas/Node"}}}
	}}}`
	original, err := openapi3.NewLoader().LoadFromData([]byte(document))
	if err != nil {
		t.Fatal(err)
	}
	compiler := exactBridgeTestCompiler(t, document, "", true)
	for _, test := range []struct {
		name  string
		value any
		valid bool
	}{
		{"Amount", json.Number("9007199254740993"), true},
		{"Amount", json.Number("9007199254740991"), false},
		{"Choice", json.Number("9007199254740993"), false},
		{"Choice", json.Number("9007199254740991"), true},
		{"Never", json.Number("9007199254740993"), false},
		{"Node", exactBridgeTestValue(t, `{"amount":9007199254740993,"next":{"amount":9007199254740993,"next":null}}`), true},
		{"Node", exactBridgeTestValue(t, `{"amount":9007199254740993,"next":{"amount":9007199254740991}}`), false},
	} {
		// 基线值刻意避开浮点舍入会反转边界的相邻小整数，先证实旧循环合同。
		if err := original.Components.Schemas[test.name].Value.VisitJSON(test.value, openapi3.EnableJSONSchema2020()); (err == nil) != test.valid {
			t.Fatalf("基线 %s：%v", test.name, err)
		}
		schema := exactBridgeTestSchema(t, compiler, "/components/schemas/"+test.name)
		if err := schema.Validate(test.value); (err == nil) != test.valid {
			t.Errorf("精确桥 %s：%v", test.name, err)
		}
	}
}
