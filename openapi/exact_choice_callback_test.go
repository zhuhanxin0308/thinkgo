package openapi_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
)

// anyOf 匹配后复访第一个成功分支，复访的返回值不会否定匹配；中立 oneOf 不复访。
func TestAudit875SelectedBranchRevisitRetainsCallbackSemantics(t *testing.T) {
	const format = "audit-875-currency"
	var calls []string
	openapi3.DefineStringFormatValidator(format, openapi3.NewCallbackValidator(func(v string) error {
		calls = append(calls, v)
		if len(calls) > 1 {
			return errors.New("货币验收回执已登记")
		}
		return nil
	}))
	t.Cleanup(func() { delete(openapi3.SchemaStringFormats, format) })
	for _, choice := range []string{"anyOf", "oneOf"} {
		for _, n := range []json.Number{"7", "9007199254740993"} {
			calls = nil
			r, err := openapi.NewRegistry(openapi3.Info{Title: "货币选择", Version: "1"})
			if err != nil {
				t.Fatal(err)
			}
			s := openapi3.NewObjectSchema().WithProperty("id", openapi3.NewIntegerSchema()).
				WithProperty("currency", openapi3.NewStringSchema().WithFormat(format))
			if err := r.AddSchema("Invoice", openapi3.NewSchemaRef("", s)); err != nil {
				t.Fatal(err)
			}
			root := openapi3.NewSchema()
			branches := openapi3.SchemaRefs{
				openapi3.NewSchemaRef("#/components/schemas/Invoice", nil),
				openapi3.NewSchemaRef("", openapi3.NewStringSchema()),
			}
			want := []string{"USD"}
			if choice == "anyOf" {
				root.AnyOf = branches
				want = append(want, "USD")
			} else {
				root.OneOf = branches
			}
			root.Example = map[string]any{"id": n, "currency": "USD"}
			if err := r.AddSchema("Choice", openapi3.NewSchemaRef("", root)); err != nil {
				t.Fatal(err)
			}
			if _, err := r.JSON(t.Context()); err != nil || !slices.Equal(want, calls) {
				t.Errorf("%s，编号 %s，预期回执 %v，实际 %v，错误 %v", choice, n, want, calls, err)
			}
		}
	}
}

// 旧版引用访值器按属性名调用业务格式。精确编号不能改变同一订单的货币回调顺序。
func TestLegacyObjectKeepsOrderedFormatFields(t *testing.T) {
	const format = "invoice-currencies-ordered"
	var calls []string
	openapi3.DefineStringFormatValidator(format, openapi3.NewCallbackValidator(func(v string) error {
		calls = append(calls, v)
		return nil
	}))
	t.Cleanup(func() { delete(openapi3.SchemaStringFormats, format) })
	names := strings.Fields("a b c d e f g h")
	for _, n := range []json.Number{"7", "9007199254740993"} {
		calls = nil
		r, err := openapi.NewRegistry(openapi3.Info{Title: "币种", Version: "1"})
		if err != nil {
			t.Fatal(err)
		}
		s := openapi3.NewObjectSchema().WithProperty("id", openapi3.NewIntegerSchema())
		value := map[string]any{"id": n}
		for _, k := range names {
			s.WithProperty(k, openapi3.NewStringSchema().WithFormat(format))
			value[k] = k
		}
		if err := r.AddSchema("Currencies", openapi3.NewSchemaRef("", s)); err != nil {
			t.Fatal(err)
		}
		choice := openapi3.NewSchema()
		choice.OneOf = openapi3.SchemaRefs{openapi3.NewSchemaRef("#/components/schemas/Currencies", nil)}
		choice.Example = value
		if err := r.AddSchema("Invoice", openapi3.NewSchemaRef("", choice)); err != nil {
			t.Fatal(err)
		}
		if _, err := r.JSON(t.Context()); err != nil || !slices.Equal(names, calls) {
			t.Errorf("%s 的合法币种访问顺序：%v，期望 %v，错误 %v", n, calls, names, err)
		}
	}
}
