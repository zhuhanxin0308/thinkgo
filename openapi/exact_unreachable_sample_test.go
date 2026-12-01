package openapi_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
)

func TestSkippedContractsDoNotValidateExactSamples(t *testing.T) {
	const format = "skipped-invoice-id"
	var calls []int64
	openapi3.DefineIntegerFormatValidator(format, openapi3.NewCallbackValidator(func(v int64) error {
		calls = append(calls, v)
		return nil
	}))
	t.Cleanup(func() { delete(openapi3.SchemaIntegerFormats, format) })
	for _, test := range []string{"冲突的路径", "同一参数列表中的共享组件"} {
		for _, n := range []json.Number{"7", "9007199254740993"} {
			t.Run(test+"/"+n.String(), func(t *testing.T) {
				calls = nil
				r, err := openapi.NewRegistry(openapi3.Info{Title: "跳过的合同", Version: "1"})
				if err != nil {
					t.Fatal(err)
				}
				s := openapi3.NewIntegerSchema().WithFormat(format).WithDefault(n)
				want, _ := n.Int64()
				wantCalls := []int64{want}
				register := func(name, path string, params ...*openapi3.Parameter) {
					op := openapi3.NewOperation()
					op.OperationID = name
					for _, p := range params {
						op.AddParameter(p)
					}
					op.AddResponse(http.StatusOK, openapi3.NewResponse().WithDescription("成功"))
					if err := r.Register(http.MethodGet, path, op); err != nil {
						t.Fatal(err)
					}
				}
				if test == "冲突的路径" {
					for _, id := range []string{"a", "b"} {
						register(id, "/orders/:"+id, openapi3.NewPathParameter(id).WithSchema(s))
					}
				} else {
					if err := r.AddSchema("ID", openapi3.NewSchemaRef("", s)); err != nil {
						t.Fatal(err)
					}
					makeID := func(name string) *openapi3.Parameter {
						p := openapi3.NewQueryParameter(name)
						p.Schema = openapi3.NewSchemaRef("#/components/schemas/ID", nil)
						return p
					}
					// 第二个参数缺少 Schema，后一个共享引用不再可达。
					register("order", "/order", makeID("first"), openapi3.NewQueryParameter("invalid"), makeID("last"))
					wantCalls = append(wantCalls, want)
				}
				_, err = r.JSON(t.Context())
				if !errors.Is(err, openapi.ErrInvalidDocument) || !slices.Equal(calls, wantCalls) {
					t.Fatalf("不可达的样本触发了格式回调：%v，期望 %v，错误 %v", calls, wantCalls, err)
				}
			})
		}
	}
}
