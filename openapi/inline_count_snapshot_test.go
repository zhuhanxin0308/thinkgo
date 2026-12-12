package openapi_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
)

func TestRegistryInlineSchemaCountSnapshot(t *testing.T) {
	for _, field := range []string{"additionalProperties", "unevaluatedProperties", "unevaluatedItems"} {
		for _, count := range []uint64{1<<53 + 1, 1 << 63, math.MaxUint64} {
			t.Run(field+"/"+strconv.FormatUint(count, 10), func(t *testing.T) {
				limit := count
				detail := &openapi3.Schema{
					MinLength: count, MaxLength: &limit, MinItems: count, MaxItems: &limit, MinProps: count, MaxProps: &limit,
					MinContains: &limit, MaxContains: &limit, Contains: openapi3.NewSchemaRef("", openapi3.NewStringSchema()),
				}
				// 在联合类型内再嵌一层属性，涵盖整段对象往返产生的精度损失。
				value := openapi3.NewObjectSchema()
				value.Properties["detail"] = openapi3.NewSchemaRef("", detail)
				root := openapi3.NewObjectSchema()
				inline := openapi3.NewSchemaRef("", value)
				switch field {
				case "additionalProperties":
					root.AdditionalProperties.Schema = inline
				case "unevaluatedProperties":
					root.UnevaluatedProperties.Schema = inline
				case "unevaluatedItems":
					root = openapi3.NewArraySchema().WithItems(openapi3.NewStringSchema())
					root.UnevaluatedItems.Schema = inline
				}
				r := pricingRegistry(t)
				addPricingSchema(t, r, "Order", root)
				limit = 0
				wire, err := r.JSON(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				var doc struct {
					Components struct {
						Schemas map[string]map[string]json.RawMessage
					}
				}
				if err := json.Unmarshal(wire, &doc); err != nil {
					t.Fatal(err)
				}
				var child struct {
					Properties map[string]map[string]json.RawMessage
				}
				if err := json.Unmarshal(doc.Components.Schemas["Order"][field], &child); err != nil {
					t.Fatal(err)
				}
				for _, key := range []string{"minLength", "maxLength", "minItems", "maxItems", "minProperties", "maxProperties", "minContains", "maxContains"} {
					if got := string(child.Properties["detail"][key]); got != strconv.FormatUint(count, 10) {
						t.Errorf("%s 的原声明 %d 导出为 %s", key, count, got)
					}
				}
			})
		}
	}
}

func TestRegisterOperationFreezesInlineCountAndReference(t *testing.T) {
	const format = "thinkgo-inline-count-order-id"
	var calls []int64
	openapi3.DefineIntegerFormatValidator(format, openapi3.NewCallbackValidator(func(v int64) error {
		calls = append(calls, v)
		return nil
	}))
	t.Cleanup(func() { delete(openapi3.SchemaIntegerFormats, format) })
	r := pricingRegistry(t)
	limit := uint64(math.MaxUint64)
	detail := openapi3.NewStringSchema()
	detail.MaxLength = &limit
	addPricingSchema(t, r, "Detail", detail)
	order := openapi3.NewObjectSchema().WithAdditionalProperties(detail)
	order.Properties["id"] = openapi3.NewSchemaRef("#/components/schemas/Detail", nil)
	response := openapi3.NewResponse().WithDescription("订单")
	response.Content = openapi3.Content{"application/json": {Schema: openapi3.NewSchemaRef("", order), Example: map[string]any{"id": "甲", "备注": "乙"}}}
	op := openapi3.NewOperation()
	op.OperationID = "getOrder"
	op.AddParameter(openapi3.NewQueryParameter("batch").WithSchema(openapi3.NewIntegerSchema().WithFormat(format).WithDefault(7)))
	op.AddResponse(http.StatusOK, response)
	if err := r.Register(http.MethodGet, "/orders", op); err != nil {
		t.Fatal(err)
	}
	h, err := r.Handler(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/schema", nil))
	if w.Code != http.StatusOK || !json.Valid(w.Body.Bytes()) || !bytes.Contains(w.Body.Bytes(), []byte(`"additionalProperties":{"maxLength":18446744073709551615`)) ||
		!bytes.Contains(w.Body.Bytes(), []byte(`"$ref":"#/components/schemas/Detail"`)) || len(calls) != 1 || calls[0] != 7 {
		t.Fatalf("处理器响应、内部引用或普通编号回调异常：状态 %d，回调 %v，正文 %s", w.Code, calls, w.Body.Bytes())
	}
}

// 64 位平台的零大小元素允许用真实 Go 数组长度生成超过浮点精度的 minItems/maxItems；
// 32 位使用可表示的长度，仍通过相同的类型化注册和 HTTP 导出入口。
const typedInlineCount = (1<<53)*(strconv.IntSize/64) + 1

func TestRegisterTypedInlineArrayCount(t *testing.T) {
	r := pricingRegistry(t)
	if err := openapi.RegisterTyped[struct{}, map[string][typedInlineCount]struct{}](r, http.MethodGet, "/counts", "getCounts", http.StatusOK); err != nil {
		t.Fatal(err)
	}
	wire, err := r.JSON(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]struct {
			Responses map[string]struct {
				Content map[string]struct {
					Schema struct {
						AdditionalProperties struct{ MinItems, MaxItems json.RawMessage }
					}
				}
			}
		}
	}
	if err := json.Unmarshal(wire, &doc); err != nil {
		t.Fatal(err)
	}
	item := doc.Paths["/counts"]["get"].Responses["200"].Content["application/json"].Schema.AdditionalProperties
	want := strconv.Itoa(typedInlineCount)
	if string(item.MinItems) != want || string(item.MaxItems) != want {
		t.Fatalf("固定数组长度 %s 在类型化导出中变为 %s..%s", want, item.MinItems, item.MaxItems)
	}
}

func TestRegisterDirectCountInResponseAndQuery(t *testing.T) {
	// 响应先经过 Responses 的私有映射，查询参数则在冻结时才经过 Paths 的私有映射。
	for _, location := range []string{"response", "query"} {
		t.Run(location, func(t *testing.T) {
			r := pricingRegistry(t)
			op := openapi3.NewOperation()
			op.OperationID = "findOrder"
			codes := openapi3.NewStringSchema().WithDefault("甲")
			codes.MinLength = math.MaxUint64
			response := openapi3.NewResponse().WithDescription("订单")
			if location == "response" {
				response.WithJSONSchema(codes)
			} else {
				op.AddParameter(openapi3.NewQueryParameter("codes").WithSchema(codes))
			}
			op.AddResponse(http.StatusOK, response)
			if err := r.Register(http.MethodGet, "/orders", op); err != nil {
				t.Fatal(err)
			}
			_, err := r.Handler(t.Context())
			if !errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), "18446744073709551615") || !strings.Contains(err.Error(), "/paths/") {
				t.Fatalf("错误应包含实际 Schema 位置与完整下限：%v", err)
			}
		})
	}
}

func TestRegisterCallbackRequestBodyCount(t *testing.T) {
	r := pricingRegistry(t)
	count := uint64(math.MaxUint64)
	note := openapi3.NewStringSchema()
	note.MaxLength = &count
	deliver := openapi3.NewOperation()
	deliver.OperationID = "deliverOrder"
	deliver.RequestBody = &openapi3.RequestBodyRef{Value: openapi3.NewRequestBody().WithJSONSchema(note)}
	deliver.AddResponse(http.StatusOK, openapi3.NewResponse().WithDescription("送达"))
	callback := openapi3.NewCallback(openapi3.WithCallback("{$request.body#/url}", &openapi3.PathItem{Post: deliver}))
	callback.Extensions = map[string]any{"x-contract": map[string]any{"maxLength": json.Number("18446744073709551616")}}
	op := openapi3.NewOperation()
	op.OperationID = "placeOrder"
	op.Callbacks = openapi3.Callbacks{"x-event": {Value: callback}}
	op.AddResponse(http.StatusOK, openapi3.NewResponse().WithDescription("接收"))
	if err := r.Register(http.MethodPost, "/orders", op); err != nil {
		t.Fatal(err)
	}
	wire, err := r.JSON(t.Context())
	if err != nil || !bytes.Contains(wire, []byte(`"maxLength":18446744073709551615`)) ||
		!bytes.Contains(wire, []byte(`"x-contract":{"maxLength":18446744073709551616}`)) {
		t.Fatalf("回调请求体计数或扩展被改写：%v，%s", err, wire)
	}
}

func TestInlineCountKeepsBooleanSchemasAndBusinessData(t *testing.T) {
	r := pricingRegistry(t)
	allowed, denied := true, false
	limit := uint64(math.MaxUint64)
	detail := openapi3.NewObjectSchema()
	detail.MaxProps = &limit
	detail.Properties["open"] = openapi3.NewSchemaRef("", &openapi3.Schema{Always: &allowed})
	detail.Properties["closed"] = openapi3.NewSchemaRef("", &openapi3.Schema{Always: &denied})
	detail.UnevaluatedProperties.Has = &denied
	detail.Properties["maxLength"] = openapi3.NewSchemaRef("", openapi3.NewIntegerSchema())
	detail.Default = map[string]any{"maxLength": json.Number("9007199254740993")}
	detail.Extensions = map[string]any{"x-invoice": map[string]any{"minItems": json.Number("18446744073709551616")}}
	addPricingSchema(t, r, "Order", openapi3.NewObjectSchema().WithAdditionalProperties(detail))
	wire, err := r.JSON(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{`"maxProperties":18446744073709551615`, `"maxLength":9007199254740993`, `"minItems":18446744073709551616`, `"closed":false`, `"open":true`, `"unevaluatedProperties":false`} {
		if !bytes.Contains(wire, []byte(fragment)) {
			t.Errorf("缺少原始合同 %s：%s", fragment, wire)
		}
	}
}

func TestInlineCountKeepsReferenceAndInvalidCountErrors(t *testing.T) {
	for _, ref := range []string{"#/components/schemas/Missing", "other.json#/components/schemas/Missing"} {
		r := pricingRegistry(t)
		limit := uint64(math.MaxUint64)
		detail := openapi3.NewObjectSchema()
		detail.MaxProps = &limit
		detail.Properties["id"] = openapi3.NewSchemaRef(ref, nil)
		addPricingSchema(t, r, "Order", openapi3.NewObjectSchema().WithAdditionalProperties(detail))
		_, err := r.Handler(t.Context())
		if !errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), "Missing") {
			t.Fatalf("应由加载器报告引用 %q 的原错误：%v", ref, err)
		}
	}
	for _, invalid := range []json.Number{"-1", "1.5", "18446744073709551616"} {
		r := pricingRegistry(t)
		child := openapi3.NewStringSchema()
		child.Extensions = map[string]any{"maxLength": invalid}
		err := r.AddSchema("Order", openapi3.NewSchemaRef("", openapi3.NewObjectSchema().WithAdditionalProperties(child)))
		if !errors.Is(err, openapi.ErrInvalidDocument) {
			t.Errorf("非法计数 %s 应在注册时报告：%v", invalid, err)
		}
	}
}

func TestInlineCountRejectsFractionsBeforeRounding(t *testing.T) {
	for _, invalid := range []json.Number{"1.00000000000000000001", "9007199254740992.5", "18446744073709550500.5", "1e-900"} {
		for _, mixed := range []bool{false, true} {
			r := pricingRegistry(t)
			child := openapi3.NewStringSchema()
			if mixed {
				count := uint64(math.MaxUint64)
				child.MaxLength = &count
			}
			child.Extensions = map[string]any{"minItems": invalid}
			err := r.AddSchema("Detail", openapi3.NewSchemaRef("", openapi3.NewObjectSchema().WithAdditionalProperties(child)))
			if !errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), invalid.String()) {
				t.Errorf("原计数 %s（混合=%t）应报告为非法整数：%v", invalid, mixed, err)
			}
		}
	}
}

func TestInlineCountKeepsIntegralDecimalForms(t *testing.T) {
	for _, tc := range []struct{ wire, want string }{
		{"1e2", "100"}, {"9007199254740993.0", "9007199254740993"}, {"9.007199254740993e15", "9007199254740993"},
		{"18446744073709551615.0", "18446744073709551615"},
	} {
		child := openapi3.NewStringSchema()
		child.Extensions = map[string]any{"maxLength": json.Number(tc.wire)}
		r := pricingRegistry(t)
		addPricingSchema(t, r, "Inline", openapi3.NewObjectSchema().WithAdditionalProperties(child))
		wire, err := r.JSON(t.Context())
		if err != nil || !bytes.Contains(wire, []byte(`"maxLength":`+tc.want)) {
			t.Errorf("内联数学整数 %s 应保留为 %s：%s，%v", tc.wire, tc.want, wire, err)
		}
		r = pricingRegistry(t)
		if err := r.AddSchema("Direct", openapi3.NewSchemaRef("", child)); !errors.Is(err, openapi.ErrInvalidDocument) {
			t.Errorf("直接 uint64 字段仍应按原生 JSON 解码器处理 %s：%v", tc.wire, err)
		}
	}
}
