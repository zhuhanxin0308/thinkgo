package openapi

import (
	"encoding/json"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

// 使用注册表真实导出对照小编号和大编号，观察组件搬入本地定义与嵌套资源的影响。
func TestReviewExactMixedResourceMatchesNative(t *testing.T) {
	for _, mode := range []string{"同根组件和定义指针", "同根组件和命名锚", "被引用组件内的定义", "嵌套ID内的组件引用", "嵌套ID同名动态锚", "嵌套ID静态指针", "相对ID与绝对资源 URI"} {
		t.Run(mode, func(t *testing.T) {
			for _, code := range []string{"USD", "840", "bad"} {
				status := func(id json.Number) error {
					r, err := NewRegistry(openapi3.Info{Title: "支付", Version: "1"})
					if err != nil {
						t.Fatal(err)
					}
					local := func(s *openapi3.Schema) *openapi3.SchemaRef { return openapi3.NewSchemaRef("", s) }
					currency := func(pattern string) *openapi3.SchemaRef {
						s := openapi3.NewStringSchema().WithPattern(pattern)
						s.DynamicAnchor = "currency"
						return local(s)
					}
					ref := func(name string, s *openapi3.Schema) *openapi3.SchemaRef {
						if err := r.AddSchema(name, local(s)); err != nil {
							t.Fatal(err)
						}
						return openapi3.NewSchemaRef("#/components/schemas/"+name, s)
					}
					payment := openapi3.NewObjectSchema()
					payment.Properties = openapi3.Schemas{"id": local(openapi3.NewIntegerSchema())}
					payment.Example = map[string]any{"id": id, "code": code}
					switch mode {
					case "同根组件和定义指针", "同根组件和命名锚":
						payment.Properties["id"] = ref("Identifier", openapi3.NewIntegerSchema())
						payment.Defs = openapi3.Schemas{"Currency": currency("^[A-Z]{3}$")}
						target := "#/$defs/Currency"
						if mode == "同根组件和命名锚" {
							target = "#currency"
						}
						payment.Properties["code"] = local(&openapi3.Schema{DynamicRef: target})
					case "被引用组件内的定义":
						quoted := &openapi3.Schema{DynamicRef: "#/$defs/Currency", Defs: openapi3.Schemas{"Currency": currency("^[A-Z]{3}$")}}
						payment.Properties["code"] = ref("Quote", quoted)
					case "嵌套ID内的组件引用":
						inner := &openapi3.Schema{SchemaID: "https://checkout.example/item", AllOf: openapi3.SchemaRefs{ref("Code", openapi3.NewStringSchema())}}
						inner.Const = "USD"
						payment.Properties["code"] = local(inner)
					case "相对ID与绝对资源 URI":
						anchored := currency("^[A-Z]{3}$")
						anchored.Value.SchemaID = "assets/currency"
						payment.Defs = openapi3.Schemas{"Code": anchored}
						payment.Properties["code"] = local(&openapi3.Schema{DynamicRef: "https://example.com/assets/currency#currency"})
					case "嵌套ID同名动态锚", "嵌套ID静态指针":
						payment.Defs = openapi3.Schemas{"Currency": currency("^[A-Z]{3}$")}
						target := "#currency"
						if mode == "嵌套ID静态指针" {
							target = "#/$defs/Currency"
						}
						inner := &openapi3.Schema{
							SchemaID: "https://checkout.example/price", DynamicRef: target,
							Defs: openapi3.Schemas{"Currency": currency("^[0-9]{3}$")},
						}
						payment.Properties["code"] = local(inner)
					}
					if err := r.AddSchema("Payment", local(payment)); err != nil {
						t.Fatal(err)
					}
					_, err = r.JSON(t.Context())
					return err
				}
				native, exact := status("7"), status("9007199254740993")
				t.Logf("币种 %s 原生通过=%t 精确通过=%t", code, native == nil, exact == nil)
				if (native == nil) != (exact == nil) {
					t.Errorf("仅改变整数编号的位宽后原有校验结论发生变化：%v / %v", native, exact)
				}
			}
		})
	}
}
