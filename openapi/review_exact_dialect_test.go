package openapi

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

// 同一份业务 Schema 的代码和控制条件与金额大小无关。原生编译器对 Unicode 表达式
// 回退到 OpenAPI 访值器时，精确金额仍应执行同一组非数值约束。
func TestReviewExactAmountKeepsUnicodePatternFallback(t *testing.T) {
	for _, code := range []string{"A", "B"} {
		for _, amount := range []json.Number{"7", "9007199254740993"} {
			r, err := NewRegistry(openapi3.Info{Title: "付款", Version: "1"})
			if err != nil {
				t.Fatal(err)
			}
			s := openapi3.NewObjectSchema()
			s.Properties = openapi3.Schemas{
				"amount": openapi3.NewSchemaRef("", openapi3.NewIntegerSchema()),
				"code":   openapi3.NewSchemaRef("", openapi3.NewStringSchema().WithPattern(`^\u0041$`)),
			}
			s.If = openapi3.NewSchemaRef("", openapi3.NewObjectSchema())
			s.Then = openapi3.NewSchemaRef("", openapi3.NewStringSchema())
			s.Example = map[string]any{"amount": amount, "code": code}
			if err := r.AddSchema("Payment", openapi3.NewSchemaRef("", s)); err != nil {
				t.Fatal(err)
			}
			_, err = r.JSON(t.Context())
			if (code == "A" && err != nil) || (code == "B" && !errors.Is(err, ErrInvalidDocument)) {
				t.Errorf("代码 %q 金额 %s：%v", code, amount, err)
			}
		}
	}
}

// 老版 OpenAPI 对浮点运算产生的微小余数有明确容差；不相关的大额凭据编号不应改变费率的核验。
func TestReviewExactIDKeepsLegacyRateValidation(t *testing.T) {
	for _, id := range []json.Number{"7", "9007199254740993"} {
		for _, rate := range []json.Number{"0.30000000000000004", "0.31"} {
			r, err := NewRegistry(openapi3.Info{Title: "费率", Version: "1"})
			if err != nil {
				t.Fatal(err)
			}
			if err := r.AddSchema("ID", openapi3.NewSchemaRef("", openapi3.NewIntegerSchema())); err != nil {
				t.Fatal(err)
			}
			multiple := 0.1
			rateSchema := openapi3.NewFloat64Schema()
			rateSchema.MultipleOf = &multiple
			s := openapi3.NewObjectSchema()
			s.Properties = openapi3.Schemas{"id": openapi3.NewSchemaRef("#/components/schemas/ID", nil), "rate": openapi3.NewSchemaRef("", rateSchema)}
			s.Example = map[string]any{"id": id, "rate": rate}
			if err := r.AddSchema("Invoice", openapi3.NewSchemaRef("", s)); err != nil {
				t.Fatal(err)
			}
			_, err = r.JSON(t.Context())
			if (rate == "0.30000000000000004" && err != nil) || (rate == "0.31" && !errors.Is(err, ErrInvalidDocument)) {
				t.Errorf("ID=%s，费率=%s：%v", id, rate, err)
			}
		}
	}
}
