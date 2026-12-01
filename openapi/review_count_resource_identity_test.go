package openapi_test

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
)

// 两个资源都在同一指针声明数组。应用规则含需投影的业务注解，内置规则仍须使用自己的下限一。
func TestReviewCountSourceIdentityAcrossRegistryResources(t *testing.T) {
	const pointer = "#/$defs/schemaArray"
	const builtin = "https://json-schema.org/draft/2020-12/meta/applicator" + pointer
	const opaque = "1e1000001"
	for _, tc := range []struct {
		name  string
		queue map[string]any
		path  string
		min   string
	}{
		{"内置下限通过", map[string]any{"standard": []any{true}}, "", ""},
		{"内置下限拒绝", map[string]any{"standard": []any{}}, "/standard", "want 1"},
		{"本地下限拒绝", map[string]any{"standard": []any{true}, "local": []any{true}}, "/local", "18446744073709551615"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := openapi.NewRegistry(openapi3.Info{Title: "配置包", Version: "1"})
			if err != nil {
				t.Fatal(err)
			}
			rules := openapi3.NewArraySchema().WithItems(&openapi3.Schema{})
			rules.MinItems = math.MaxUint64
			rules.Extensions = map[string]any{"x-sequence": json.Number(opaque)}
			bundle := openapi3.NewObjectSchema()
			bundle.Defs = openapi3.Schemas{"schemaArray": openapi3.NewSchemaRef("", rules)}
			bundle.Properties["standard"] = openapi3.NewSchemaRef("", &openapi3.Schema{DynamicRef: builtin})
			bundle.Properties["local"] = openapi3.NewSchemaRef("", &openapi3.Schema{DynamicRef: pointer})
			tc.queue["id"] = json.Number("9007199254740993")
			bundle.Default = tc.queue
			if err := r.AddSchema("Bundle", openapi3.NewSchemaRef("", bundle)); err != nil {
				t.Fatal(err)
			}
			wire, err := r.JSON(t.Context())
			if tc.min == "" {
				if err != nil || !strings.Contains(string(wire), opaque) || !strings.Contains(string(wire), "18446744073709551615") {
					t.Fatalf("发布失去来源或精度：%s，%v", wire, err)
				}
			} else if !errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), tc.path) || !strings.Contains(err.Error(), tc.min) {
				t.Fatalf("期望规则位置 %s、下限 %s，得到 %v", tc.path, tc.min, err)
			}
		})
	}
}
