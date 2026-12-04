package openapi_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	framework "github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/binding"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
	"github.com/zhuhanxin0308/thinkgo/v3/testkit"
)

type logisticsCode struct {
	Warehouse string `json:"warehouse"`
	Number    int    `json:"number"`
}

func (code logisticsCode) MarshalText() ([]byte, error) {
	return []byte(fmt.Sprintf("%s-%d", code.Warehouse, code.Number)), nil
}

type deliveryLabel struct {
	Code logisticsCode `json:"code" default:"{\"warehouse\":\"EU\",\"number\":7}"`
}

type deliveryLabelInput struct {
	binding.Input
	Code logisticsCode `json:"code"`
}

func TestFiniteTextStructJSONResponseMatchesOpenAPI(t *testing.T) {
	registry, err := openapi.NewRegistry(openapi3.Info{Title: "物流", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	code := logisticsCode{Warehouse: "EU", Number: 7}
	tests := []struct {
		name     string
		method   string
		callback any
		request  any
		wire     string
	}{
		{"code", http.MethodGet, func() logisticsCode { return code }, nil, `"EU-7"`},
		{"missing", http.MethodGet, func() *logisticsCode { return nil }, nil, `null`},
		{"label", http.MethodGet, func() deliveryLabel { return deliveryLabel{Code: code} }, nil, `{"code":"EU-7"}`},
		{"submit", http.MethodPost, func(input deliveryLabelInput) logisticsCode { return input.Code },
			map[string]any{"code": map[string]any{"warehouse": "EU", "number": 7}}, `"EU-7"`},
	}
	host := testkit.New(t, testkit.Options{Register: func(app *framework.App) error {
		return app.RegisterRouteLoader(func(app *framework.App) error {
			for _, tt := range tests {
				if err := openapi.Handle(app.Route(), registry, openapi.Operation{Method: tt.method, Path: "/" + tt.name, OperationID: tt.name}, tt.callback); err != nil {
					return err
				}
			}
			return nil
		})
	}})
	document, err := registry.JSON(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	spec, err := openapi3.NewLoader().LoadFromData(document)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := "/" + tt.name
			resp, err := host.JSON(tt.method, path, tt.request)
			if err != nil || resp.Code != 200 || resp.Body.String() != tt.wire {
				t.Fatalf("实际响应=%v 错误=%v 预期=%s", resp, err, tt.wire)
			}
			var actual any
			if err := json.Unmarshal(resp.Body.Bytes(), &actual); err != nil {
				t.Fatal(err)
			}
			operation := spec.Paths.Value(path).Get
			if tt.method == http.MethodPost {
				operation = spec.Paths.Value(path).Post
				request := operation.RequestBody.Value.Content["application/json"].Schema.Value
				if err := request.VisitJSON(tt.request, openapi3.EnableJSONSchema2020()); err != nil {
					t.Errorf("请求方向不再使用对象编码: %v", err)
				}
			}
			schema := operation.Responses.Status(http.StatusOK).Value.Content["application/json"].Schema.Value
			if err := schema.VisitJSON(actual, openapi3.EnableJSONSchema2020()); err != nil {
				t.Errorf("OpenAPI 拒绝真实响应 %s: %v", resp.Body.String(), err)
			}
			if tt.name == "missing" {
				return // nil 指针仍可编码为 null，已通过同一个 Schema 校验。
			}
			field := schema
			if tt.name == "label" {
				field = schema.Properties["code"].Value
				if field.Default != "EU-7" {
					t.Errorf("默认值没有使用响应文本编码: %#v", field.Default)
				}
			}
			if !field.Type.Is("string") {
				t.Errorf("响应字段并非 string Schema: %#v", field.Type)
			}
		})
	}
}

// 有自定义 JSON 编码时，文本编码并不决定序列化形状；自动推导仍要求显式契约。
type logisticsJSONCode struct{ logisticsCode }

func (logisticsJSONCode) MarshalJSON() ([]byte, error) { return []byte(`"explicit"`), nil }

func TestFiniteTextStructDoesNotOverrideJSONEncoding(t *testing.T) {
	registry, err := openapi.NewRegistry(openapi3.Info{Title: "物流", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	err = openapi.RegisterTyped[binding.Input, logisticsJSONCode](registry, http.MethodGet, "/explicit", "explicit", http.StatusOK)
	if !errors.Is(err, binding.ErrDefinition) {
		t.Fatalf("自定义 JSON 输出绕过了自动推导限制: %v", err)
	}
}

type recursiveLogisticsCode struct {
	Next *recursiveLogisticsCode `json:"next"`
}

func (recursiveLogisticsCode) MarshalText() ([]byte, error) { return []byte("code"), nil }

// 普通递归结构体沿用原来的组件契约，不被有限结构体的文本规则展开。
func TestRecursiveTextStructKeepsExistingSchema(t *testing.T) {
	registry, err := openapi.NewRegistry(openapi3.Info{Title: "物流", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := openapi.RegisterTyped[binding.Input, recursiveLogisticsCode](registry, http.MethodGet, "/recursive", "recursive", http.StatusOK); err != nil {
		t.Fatal(err)
	}
	document, err := registry.JSON(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	spec, err := openapi3.NewLoader().LoadFromData(document)
	if err != nil {
		t.Fatal(err)
	}
	schema := spec.Paths.Value("/recursive").Get.Responses.Status(http.StatusOK).Value.Content["application/json"].Schema.Value
	if !schema.Type.Is("object") || schema.Properties["next"] == nil {
		t.Fatalf("递归响应契约意外改动: %#v", schema)
	}
}
