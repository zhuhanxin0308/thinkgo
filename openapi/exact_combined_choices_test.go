package openapi_test

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
)

// 第一种组合拒绝了对象后，第二种组合中的业务函数不会处理这份订单。
func TestReviewFailedOneOfSkipsFollowingAnyOf(t *testing.T) {
	const format = "review-deferred-currency"
	var calls []string
	openapi3.DefineStringFormatValidator(format, openapi3.NewCallbackValidator(func(code string) error {
		calls = append(calls, code)
		return nil
	}))
	t.Cleanup(func() { delete(openapi3.SchemaStringFormats, format) })
	for _, n := range []json.Number{"7", "9007199254740993"} {
		calls = nil
		r, err := openapi.NewRegistry(openapi3.Info{Title: "结算", Version: "1"})
		if err != nil {
			t.Fatal(err)
		}
		order := openapi3.NewObjectSchema().WithProperty("currency", openapi3.NewStringSchema().WithFormat(format))
		if err := r.AddSchema("Order", openapi3.NewSchemaRef("", order)); err != nil {
			t.Fatal(err)
		}
		choice := openapi3.NewObjectSchema().WithProperty("currency", openapi3.NewStringSchema().WithFormat(format))
		choice.OneOf = openapi3.SchemaRefs{openapi3.NewSchemaRef("", openapi3.NewStringSchema())}
		choice.AnyOf = openapi3.SchemaRefs{openapi3.NewSchemaRef("#/components/schemas/Order", nil)}
		choice.Example = map[string]any{"id": n, "currency": "USD"}
		if err := r.AddSchema("Access", openapi3.NewSchemaRef("", choice)); err != nil {
			t.Fatal(err)
		}
		_, err = r.JSON(t.Context())
		t.Logf("%s 回调 %v", n, calls)
		if !errors.Is(err, openapi.ErrInvalidDocument) || len(calls) != 0 {
			t.Errorf("%s 调用了被前序规则阻止的校验：%v，错误 %v", n, calls, err)
		}
	}
}
