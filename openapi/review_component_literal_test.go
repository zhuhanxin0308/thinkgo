package openapi

import (
	"encoding/json"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

// 有效组件引用同时可能是版本清单中的业务数据，比较两个编号范围实际选择的规则。
func TestReviewNativeComponentReferenceLiteral(t *testing.T) {
	const component = "#/components/schemas/Identifier"
	for _, keyword := range []string{"const", "enum"} {
		for _, label := range []string{component, "#/$defs/ref0", "other"} {
			validate := func(id json.Number) error {
				r, err := NewRegistry(openapi3.Info{Title: "交付清单", Version: "1"})
				if err != nil {
					t.Fatal(err)
				}
				identifier := openapi3.NewIntegerSchema()
				if err := r.AddSchema("Identifier", openapi3.NewSchemaRef("", identifier)); err != nil {
					t.Fatal(err)
				}
				root := openapi3.NewObjectSchema()
				payload := map[string]any{"$ref": component}
				manifest := openapi3.NewObjectSchema()
				if keyword == "const" {
					manifest.Const = payload
				} else {
					manifest.Enum = []any{payload}
					root.If = openapi3.NewSchemaRef("", openapi3.NewObjectSchema())
				}
				root.Properties = openapi3.Schemas{
					"id":       openapi3.NewSchemaRef(component, identifier),
					"manifest": openapi3.NewSchemaRef("", manifest),
				}
				root.Example = map[string]any{"id": id, "manifest": map[string]any{"$ref": label}}
				if err := r.AddSchema("Delivery", openapi3.NewSchemaRef("", root)); err != nil {
					t.Fatal(err)
				}
				_, err = r.JSON(t.Context())
				return err
			}
			native, exact := validate("7"), validate("9007199254740993")
			t.Logf("%s，标签 %s，小编号通过=%t，大编号通过=%t", keyword, label, native == nil, exact == nil)
			if (native == nil) != (exact == nil) {
				t.Errorf("两个编号范围的 Schema 判定不一致：%v / %v", native, exact)
			}
		}
	}
}

// 编译时只识别实际导入的组件。清单中的外部编号始终是普通数据，导出仍保留用户声明的约束及示例。
func TestExactComponentLiteralKeepsSourceAndInstance(t *testing.T) {
	const component = "#/components/schemas/Identifier"
	const unknown = "#/components/schemas/Unregistered"
	const alias = "#/$defs/ref0"
	manifest := func(ref string) []any {
		return []any{map[string]any{"$ref": ref}, map[string]any{"$ref": unknown}}
	}
	r, err := NewRegistry(openapi3.Info{Title: "清单", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	id := openapi3.NewIntegerSchema()
	if err := r.AddSchema("Identifier", openapi3.NewSchemaRef("", id)); err != nil {
		t.Fatal(err)
	}
	payload := openapi3.NewSchema()
	payload.Const = manifest(component)
	payment := openapi3.NewObjectSchema()
	payment.Properties = openapi3.Schemas{"id": openapi3.NewSchemaRef(component, id), "manifest": openapi3.NewSchemaRef("", payload)}
	payment.Example = map[string]any{"id": json.Number("9007199254740993"), "manifest": manifest(alias)}
	if err := r.AddSchema("Payment", openapi3.NewSchemaRef("", payment)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		data, err := r.JSON(t.Context())
		if err != nil {
			t.Fatalf("清单字面值不能触发对未注册组件的加载：%v", err)
		}
		var document map[string]any
		if err := json.Unmarshal(data, &document); err != nil {
			t.Fatal(err)
		}
		wire := (wireLocation{value: document}).atPointer("/components/schemas/Payment")
		for pointer, want := range map[string]string{
			"/properties/manifest/const/0/$ref": component,
			"/properties/manifest/const/1/$ref": unknown,
			"/example/manifest/0/$ref":          alias,
			"/example/manifest/1/$ref":          unknown,
		} {
			if got := wire.atPointer(pointer).value; got != want {
				t.Errorf("发布字段 %s 被改为 %v，原值为 %s", pointer, got, want)
			}
		}
	}
}
