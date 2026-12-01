package openapi

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

// 金额编号与货币代码的 Schema 资源相互独立。内部动态引用应当在业务 Schema 内查找其定义。
func TestReviewExactPaymentKeepsDynamicResourceScope(t *testing.T) {
	for _, ref := range []string{"#/$defs/Currency", "#currency"} {
		t.Run(ref, func(t *testing.T) {
			reviewPaymentResource(t, ref)
		})
	}
}

func reviewPaymentResource(t *testing.T, ref string) {
	t.Helper()
	for _, id := range []json.Number{"7", "9007199254740993"} {
		for _, code := range []string{"USD", "bad"} {
			r, err := NewRegistry(openapi3.Info{Title: "付款", Version: "1"})
			if err != nil {
				t.Fatal(err)
			}
			schema := openapi3.NewObjectSchema()
			currency := openapi3.NewStringSchema().WithPattern("^[A-Z]{3}$")
			currency.DynamicAnchor = "currency"
			schema.Defs = openapi3.Schemas{"Currency": openapi3.NewSchemaRef("", currency)}
			schema.Properties = openapi3.Schemas{
				"id":       openapi3.NewSchemaRef("", openapi3.NewIntegerSchema()),
				"currency": openapi3.NewSchemaRef("", &openapi3.Schema{DynamicRef: ref}),
			}
			schema.Example = map[string]any{"id": id, "currency": code}
			if err := r.AddSchema("Payment", openapi3.NewSchemaRef("", schema)); err != nil {
				t.Fatal(err)
			}
			_, err = r.JSON(t.Context())
			if (code == "USD" && err != nil) || (code == "bad" && !errors.Is(err, ErrInvalidDocument)) {
				t.Errorf("付款编号 %s，货币 %q：%v", id, code, err)
			}
		}
	}
}

// 各自独立的业务资源可以使用同名锚点；一个组件的正则不能覆盖另一个组件的业务条件。
func TestReviewExactComponentsKeepSeparateCurrencyAnchors(t *testing.T) {
	for _, id := range []json.Number{"7", "9007199254740993"} {
		for _, refund := range []string{"840", "USD"} {
			r, err := NewRegistry(openapi3.Info{Title: "支付与退款", Version: "1"})
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range []struct{ name, pattern, code string }{
				{"Payment", "^[A-Z]{3}$", "USD"},
				{"Refund", "^[0-9]{3}$", refund},
			} {
				currency := openapi3.NewStringSchema().WithPattern(entry.pattern)
				currency.DynamicAnchor = "currency"
				schema := openapi3.NewObjectSchema()
				schema.Defs = openapi3.Schemas{"Currency": openapi3.NewSchemaRef("", currency)}
				schema.Properties = openapi3.Schemas{
					"id":       openapi3.NewSchemaRef("", openapi3.NewIntegerSchema()),
					"currency": openapi3.NewSchemaRef("", &openapi3.Schema{DynamicRef: "#currency"}),
				}
				schema.Example = map[string]any{"id": id, "currency": entry.code}
				if err := r.AddSchema(entry.name, openapi3.NewSchemaRef("", schema)); err != nil {
					t.Fatal(err)
				}
			}
			_, err = r.JSON(t.Context())
			if (refund == "840" && err != nil) || (refund == "USD" && !errors.Is(err, ErrInvalidDocument)) {
				t.Errorf("编号 %s，退款货币 %q：%v", id, refund, err)
			}
		}
	}
}
