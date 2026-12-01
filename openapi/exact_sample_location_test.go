package openapi_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
)

// 同一次成员验证包含多个参数。只应把实例错误归到失败参数的真实注解。
func TestReviewPreciseFailureIdentifiesRealParameterAndExample(t *testing.T) {
	for _, number := range []json.Number{"7", "9007199254740993"} {
		r, err := openapi.NewRegistry(openapi3.Info{Title: "发票", Version: "1"})
		if err != nil {
			t.Fatal(err)
		}
		s := openapi3.NewIntegerSchema().WithMax(5)
		s.Example = number
		s.Extensions = map[string]any{"unexpected": true}
		op := openapi3.NewOperation()
		op.OperationID = "invoice"
		op.AddParameter(openapi3.NewQueryParameter("unrelated_note").WithSchema(openapi3.NewStringSchema()))
		op.AddParameter(openapi3.NewQueryParameter("invoice_id").WithSchema(s))
		op.AddResponse(http.StatusOK, openapi3.NewResponse().WithDescription("成功"))
		if err := r.Register(http.MethodGet, "/invoice", op); err != nil {
			t.Fatal(err)
		}
		_, err = r.JSON(t.Context())
		if !errors.Is(err, openapi.ErrInvalidDocument) {
			t.Fatalf("%s 应拒绝不合法的示例：%v", number, err)
		}
		t.Logf("%s：%v", number, err)
		if got := err.Error(); !strings.Contains(got, "invoice_id") || strings.Contains(got, "unrelated_note") || strings.Contains(got, "invalid default") || strings.Contains(got, "unexpected") {
			t.Errorf("%s 报错字段错误：%v", number, err)
		}
	}
}
