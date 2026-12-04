package openapi_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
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

type labelCode struct {
	Text string `json:"text"`
}

func (code labelCode) MarshalText() ([]byte, error) { return []byte(code.Text), nil }

type defaultedLabelResponse struct {
	Empty labelCode `json:"empty" validate:"required|length:1" default:"{\"text\":\"\"}"`
	Named labelCode `json:"named" validate:"required|length:1" default:"{\"text\":\"EU\"}"`
}

type requiredLabelResponse struct {
	Code labelCode `json:"code" validate:"required|length:1"`
}

type requiredLabelInput struct {
	binding.Input
	Code labelCode `json:"code" validate:"required|length:1"`
}

func TestTextStructResponseKeepsObjectFieldRules(t *testing.T) {
	registry, err := openapi.NewRegistry(openapi3.Info{Title: "物流标签", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	host := testkit.New(t, testkit.Options{Register: func(app *framework.App) error {
		return app.RegisterRouteLoader(func(app *framework.App) error {
			router := app.Route()
			if err := openapi.Handle(router, registry, openapi.Operation{Method: http.MethodGet, Path: "/defaults", OperationID: "defaults"}, func() defaultedLabelResponse {
				return defaultedLabelResponse{Named: labelCode{Text: "EU"}}
			}); err != nil {
				return err
			}
			return openapi.Handle(router, registry, openapi.Operation{Method: http.MethodPost, Path: "/label", OperationID: "label"}, func(input requiredLabelInput) requiredLabelResponse {
				return requiredLabelResponse{Code: input.Code}
			})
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
	responseSchema := func(operation *openapi3.Operation) *openapi3.Schema {
		return operation.Responses.Status(http.StatusOK).Value.Content["application/json"].Schema.Value
	}
	get := responseSchema(spec.Paths.Value("/defaults").Get)
	post := spec.Paths.Value("/label").Post
	visit := openapi3.EnableJSONSchema2020()
	for name, want := range map[string]any{"empty": "", "named": "EU"} {
		field := get.Properties[name].Value
		if !field.Type.Is("string") || field.Default != want || field.Extensions["x-thinkgo-validation"] != "required|length:1" {
			t.Errorf("响应字段 %s 未保留文本默认值或原验证规则: %#v", name, field)
		}
	}
	assertResponse := func(method, path string, body any, wire string, schema *openapi3.Schema) {
		t.Helper()
		resp, err := host.JSON(method, path, body)
		if err != nil || resp.Code != http.StatusOK || resp.Body.String() != wire {
			t.Fatalf("实际响应=%v 错误=%v 预期=%s", resp, err, wire)
		}
		var actual any
		if err := json.Unmarshal(resp.Body.Bytes(), &actual); err != nil {
			t.Fatal(err)
		}
		if err := schema.VisitJSON(actual, visit); err != nil {
			t.Errorf("响应契约拒绝 %s: %v", wire, err)
		}
	}
	assertResponse(http.MethodGet, "/defaults", nil, `{"empty":"","named":"EU"}`, get)
	out := responseSchema(post)
	if out.Properties["code"].Value.Default != nil || out.VisitJSON(map[string]any{}, visit) == nil ||
		out.VisitJSON(map[string]any{"code": nil}, visit) == nil {
		t.Errorf("无默认值的响应字段仍须存在且非 null: %#v", out)
	}

	request := post.RequestBody.Value.Content["application/json"].Schema.Value
	for _, value := range []string{"", "EU"} {
		object := map[string]any{"code": map[string]any{"text": value}}
		if err := request.VisitJSON(object, visit); err != nil {
			t.Errorf("请求契约拒绝对象: %v", err)
		}
		assertResponse(http.MethodPost, "/label", object, fmt.Sprintf(`{"code":%q}`, value), out)
	}
	for _, invalid := range []struct {
		body   map[string]any
		status int
		rule   string
	}{
		{map[string]any{}, http.StatusUnprocessableEntity, "required"},
		{map[string]any{"code": nil}, http.StatusBadRequest, "null"},
		{map[string]any{"code": "EU"}, http.StatusBadRequest, "type"},
	} {
		if err := request.VisitJSON(invalid.body, visit); err == nil {
			t.Errorf("请求契约错误接受了 %#v", invalid.body)
		}
		resp, err := host.JSON(http.MethodPost, "/label", invalid.body)
		if err != nil || resp.Code != invalid.status || !strings.Contains(resp.Body.String(), `"rule":"`+invalid.rule+`"`) {
			t.Errorf("绑定应以 %s 拒绝 %#v: %v %v", invalid.rule, invalid.body, resp, err)
		}
	}
}
