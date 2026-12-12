package openapi

import (
	"github.com/getkin/kin-openapi/openapi3"
	"testing"
)

// 标准扩展不能触发第二次遍历。只有确实移除过键时才需要还原并复查文档。
func TestNativeValidationSkipsUnchangedExtensions(t *testing.T) {
	s := openapi3.NewStringSchema()
	components := openapi3.NewComponents()
	components.Schemas = openapi3.Schemas{"Example": openapi3.NewSchemaRef("", s)}
	document := &openapi3.T{OpenAPI: "3.1.0", Info: &openapi3.Info{Title: "示例", Version: "1"}, Paths: openapi3.NewPaths(), Components: &components}
	for _, extensions := range []map[string]any{nil, {"x-owner": "team"}} {
		s.Extensions = extensions
		if restore := stripDocumentSchemaExtensions(document); restore != nil {
			t.Fatal("没有移除任何键时不应安排第二次校验")
		}
		if err := validateNativeStructure(t.Context(), document); err != nil {
			t.Fatal(err)
		}
	}
	s.Extensions = map[string]any{"x-owner": "team", "bad-key": true}
	if err := validateNativeStructure(t.Context(), document); err == nil || s.Extensions["bad-key"] != true || s.Extensions["x-owner"] != "team" {
		t.Fatalf("非法扩展漏检或原文未还原: %v %v", s.Extensions, err)
	}
}

// 没有 default 或 example 时也必须对源文档中的倍数因子做结构校验。
func TestExactMultipleOfWithoutSamples(t *testing.T) {
	for _, tc := range []struct {
		factor string
		valid  bool
	}{
		{"-1e-400", false}, {"-1e400", false}, {"-0.000", false}, {"0", false}, {"-0.100000000000000000001", false}, {"1e-400", true}, {"0.100000000000000000001", true}, {"2", true},
	} {
		doc := []byte(`{"openapi":"3.1.0","info":{"title":"数值","version":"1"},"paths":{},"components":{"schemas":{"Price":{"type":"number","multipleOf":` + tc.factor + `}}}}`)
		if err := validateOpenAPIDocument(t.Context(), doc); (err == nil) != tc.valid {
			t.Errorf("multipleOf=%s，期望合法=%t，实际错误=%v", tc.factor, tc.valid, err)
		}
	}
}
