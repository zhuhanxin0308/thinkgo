package openapi_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
)

// 一次 Schema.Validate 内共享和循环仅访问一次，路径与组件两次独立验证各自拥有访问集。
func TestAudit875IndependentRootsShareChildrenWithinEachRoot(t *testing.T) {
	const format = "audit-875-dag"
	var calls []int64
	openapi3.DefineIntegerFormatValidator(format, openapi3.NewCallbackValidator(func(v int64) error {
		calls = append(calls, v)
		if len(calls) == 2 {
			return errors.New("第二个合同的编号校验失败")
		}
		return nil
	}))
	t.Cleanup(func() { delete(openapi3.SchemaIntegerFormats, format) })
	for _, number := range []json.Number{"7", "9007199254740993"} {
		calls = nil
		registry, err := openapi.NewRegistry(openapi3.Info{Title: "共享发票", Version: "1"})
		if err != nil {
			t.Fatal(err)
		}
		id := openapi3.NewIntegerSchema().WithFormat(format).WithDefault(number)
		if err := registry.AddSchema("AccountID", openapi3.NewSchemaRef("", id)); err != nil {
			t.Fatal(err)
		}
		ref := func(name string) *openapi3.SchemaRef { return openapi3.NewSchemaRef("#/components/schemas/"+name, nil) }
		account := openapi3.NewObjectSchema().WithPropertyRef("bill", ref("AccountID")).
			WithPropertyRef("payment", ref("AccountID")).WithPropertyRef("parent", ref("Account"))
		if err := registry.AddSchema("Account", openapi3.NewSchemaRef("", account)); err != nil {
			t.Fatal(err)
		}
		p := openapi3.NewQueryParameter("account")
		p.Schema = ref("Account")
		op := openapi3.NewOperation()
		op.OperationID = "account"
		op.AddParameter(p)
		op.AddResponse(http.StatusOK, openapi3.NewResponse().WithDescription("成功"))
		if err := registry.Register(http.MethodGet, "/account", op); err != nil {
			t.Fatal(err)
		}
		_, err = registry.JSON(t.Context())
		want, _ := number.Int64()
		if !errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), "第二个合同") ||
			!slices.Equal(calls, []int64{want, want, want}) {
			t.Errorf("数值 %s 的三次根校验应观察到第二次失败：回调 %v，错误 %v", number, calls, err)
		}
	}
}

// 同一 Schema 的错误默认值应阻止其示例回调，但同级另一组件仍需按既有多错误规则验证。
func TestAudit875ContinuesSiblingsAndStopsBeforeOwnExample(t *testing.T) {
	const format = "audit-875-annotations"
	var calls []int64
	openapi3.DefineIntegerFormatValidator(format, openapi3.NewCallbackValidator(func(v int64) error {
		calls = append(calls, v)
		return errors.New("禁止默认值")
	}))
	t.Cleanup(func() { delete(openapi3.SchemaIntegerFormats, format) })
	for _, number := range []json.Number{"7", "9007199254740993"} {
		calls = nil
		r, err := openapi.NewRegistry(openapi3.Info{Title: "两份合同", Version: "1"})
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"FirstOrder", "RefundOrder"} {
			s := openapi3.NewIntegerSchema().WithFormat(format).WithDefault(number)
			s.Example = json.Number("17")
			if err := r.AddSchema(name, openapi3.NewSchemaRef("", s)); err != nil {
				t.Fatal(err)
			}
		}
		_, err = r.JSON(t.Context())
		want, _ := number.Int64()
		if !errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), "FirstOrder") ||
			!strings.Contains(err.Error(), "RefundOrder") || !slices.Equal(calls, []int64{want, want}) {
			t.Errorf("数值 %s 的两个组成部分各应只拒绝其默认值，实际回调 %v，错误 %v", number, calls, err)
		}
	}
}

// 两个普通组件夹着一个精确组件，三次公开回调仍应按组件名稳定访问。
func TestExactDefaultKeepsIndependentFormatOrder(t *testing.T) {
	const format = "component-number-order"
	var calls []int64
	openapi3.DefineIntegerFormatValidator(format, openapi3.NewCallbackValidator(func(v int64) error {
		calls = append(calls, v)
		return nil
	}))
	t.Cleanup(func() { delete(openapi3.SchemaIntegerFormats, format) })
	r, err := openapi.NewRegistry(openapi3.Info{Title: "顺序", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]json.Number{"First": "1", "Second": "9007199254740993", "Third": "3"} {
		s := openapi3.NewIntegerSchema().WithFormat(format)
		s.Default = id
		if err := r.AddSchema(name, openapi3.NewSchemaRef("", s)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.JSON(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(calls, []int64{1, 9007199254740993, 3}) {
		t.Fatalf("精确校验改变格式回调顺序：%v", calls)
	}
}

// 同一 Schema 先接受默认值，才检查附加关键字。后面的结构错误不能提前跳过业务回调。
func TestExactDefaultPrecedesInvalidSiblingKeyword(t *testing.T) {
	const format = "invoice-structure-order"
	var calls []int64
	openapi3.DefineIntegerFormatValidator(format, openapi3.NewCallbackValidator(func(v int64) error {
		calls = append(calls, v)
		return nil
	}))
	t.Cleanup(func() { delete(openapi3.SchemaIntegerFormats, format) })
	for _, n := range []json.Number{"7", "9007199254740993"} {
		calls = nil
		r, err := openapi.NewRegistry(openapi3.Info{Title: "结构与默认值", Version: "1"})
		if err != nil {
			t.Fatal(err)
		}
		s := openapi3.NewIntegerSchema().WithFormat(format).WithDefault(n)
		s.Extensions = map[string]any{"unexpected": true}
		if err := r.AddSchema("InvoiceID", openapi3.NewSchemaRef("", s)); err != nil {
			t.Fatal(err)
		}
		_, err = r.JSON(t.Context())
		want, _ := n.Int64()
		if !errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), "unexpected") || !slices.Equal(calls, []int64{want}) {
			t.Errorf("默认值 %s 应在附加关键字报错前校验：回调 %v，错误 %v", n, calls, err)
		}
	}
}

// 文档结构错误与独立组件的实例错误可以在一次发布校验中同时报告。
func TestAudit875ReportsIndependentStructuralAndSampleErrors(t *testing.T) {
	for _, number := range []json.Number{"7", "9007199254740993"} {
		r, err := openapi.NewRegistry(openapi3.Info{Title: "结算", Version: "1"})
		if err != nil {
			t.Fatal(err)
		}
		badShape := openapi3.NewSchema()
		badShape.Type = &openapi3.Types{"not-an-openapi-type"}
		if err := r.AddSchema("AddressShape", openapi3.NewSchemaRef("", badShape)); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"InvoiceAmount", "PaymentAmount"} {
			badSample := openapi3.NewIntegerSchema().WithMax(5).WithDefault(number)
			if err := r.AddSchema(name, openapi3.NewSchemaRef("", badSample)); err != nil {
				t.Fatal(err)
			}
		}
		_, err = r.JSON(t.Context())
		if !errors.Is(err, openapi.ErrInvalidDocument) {
			t.Fatalf("数值 %s，未报告非法文档：%v", number, err)
		}
		for _, name := range []string{"AddressShape", "InvoiceAmount", "PaymentAmount"} {
			if !strings.Contains(err.Error(), name) {
				t.Errorf("数值 %s 缺少组件 %s 的诊断：%v", number, name, err)
			}
		}
	}
}

// 参数、请求体、响应体和组件各自停在首个业务拒绝，同一成员后面的结构错误不应遮蔽它。
func TestExactRejectionPrecedesLaterMemberStructure(t *testing.T) {
	const format = "invoice-id-rejected"
	var calls []int64
	openapi3.DefineIntegerFormatValidator(format, openapi3.NewCallbackValidator(func(v int64) error {
		calls = append(calls, v)
		return errors.New("业务编号被拒绝")
	}))
	t.Cleanup(func() { delete(openapi3.SchemaIntegerFormats, format) })
	for _, n := range []json.Number{"7", "9007199254740993"} {
		calls = nil
		r, err := openapi.NewRegistry(openapi3.Info{Title: "拒绝顺序", Version: "1"})
		if err != nil {
			t.Fatal(err)
		}
		schema := openapi3.NewIntegerSchema().WithFormat(format).WithDefault(n)
		schema.Extensions = map[string]any{"later-structure": true}
		if err := r.AddSchema("Invoice", openapi3.NewSchemaRef("", schema)); err != nil {
			t.Fatal(err)
		}
		op := openapi3.NewOperation()
		op.OperationID = "invoice"
		op.AddParameter(openapi3.NewQueryParameter("id").WithSchema(schema))
		op.RequestBody = &openapi3.RequestBodyRef{Value: openapi3.NewRequestBody().WithJSONSchema(schema)}
		op.AddResponse(http.StatusOK, openapi3.NewResponse().WithDescription("成功").WithJSONSchema(schema))
		if err := r.Register(http.MethodPost, "/invoice", op); err != nil {
			t.Fatal(err)
		}
		_, err = r.JSON(t.Context())
		value, _ := n.Int64()
		if !errors.Is(err, openapi.ErrInvalidDocument) || strings.Contains(err.Error(), "later-structure") ||
			!strings.Contains(err.Error(), "业务编号被拒绝") || !slices.Equal(calls, []int64{value, value, value, value}) {
			t.Errorf("数值 %s 的业务拒绝必须阻断各自后续结构检查：%v，%v", n, calls, err)
		}
	}
}
