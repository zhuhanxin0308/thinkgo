package openapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/binding"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
	"github.com/zhuhanxin0308/thinkgo/v3/testkit"
)

type publicStatus int
type submittedStatus int
type editableStatus int
type symmetricStatus int
type packedStatus byte
type appendedStatus int

func (value packedStatus) MarshalText() ([]byte, error) { return publicStatus(value).MarshalText() }

func (value appendedStatus) AppendText(dst []byte) ([]byte, error) {
	return strconv.AppendInt(dst, int64(value), 10), nil
}

func (value publicStatus) MarshalText() ([]byte, error) {
	return []byte(fmt.Sprintf("status-%d", value)), nil
}

func (value *submittedStatus) UnmarshalText(data []byte) error {
	parsed, err := strconv.Atoi(string(data))
	*value = submittedStatus(parsed)
	return err
}

func (value *editableStatus) MarshalText() ([]byte, error) {
	return publicStatus(*value).MarshalText()
}

func (value symmetricStatus) MarshalText() ([]byte, error) { return publicStatus(value).MarshalText() }
func (value *symmetricStatus) UnmarshalText(data []byte) error {
	return (*submittedStatus)(value).UnmarshalText(data)
}

type statusEntry struct {
	Status editableStatus `json:"status"`
}

type statusGroups struct {
	Entry    statusEntry                   `json:"entry"`
	Rows     []statusEntry                 `json:"rows"`
	Index    map[string]statusEntry        `json:"index"`
	Array    [1]statusEntry                `json:"array"`
	Optional binding.Optional[statusEntry] `json:"optional"`
	Named    publicStatus                  `json:"named,string" default:"7"`
}

// 对象默认值来自请求方向的绑定字面量，发布到响应文档时应与同一业务值经过 JSON 编码后的形状一致。
func TestNestedDefaultsUseScalarResponseEncoding(t *testing.T) {
	type entry struct {
		Named publicStatus `json:"named"`
	}
	type result struct {
		Entry entry `json:"entry" default:"{\"named\":7}"`
	}
	registry, err := openapi.NewRegistry(openapi3.Info{Title: "状态默认值", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := openapi.RegisterTyped[binding.Input, result](registry, http.MethodGet, "/status", "status", http.StatusOK); err != nil {
		t.Fatal(err)
	}
	data, err := registry.JSON(t.Context())
	if err != nil {
		t.Fatalf("合法默认值使已注册的响应契约无法导出：%v", err)
	}
	spec, err := openapi3.NewLoader().LoadFromData(data)
	if err != nil {
		t.Fatal(err)
	}
	schema := spec.Paths.Value("/status").Get.Responses.Status(http.StatusOK).Value.Content["application/json"].Schema.Value
	if got, _ := schema.Properties["entry"].Value.Default.(map[string]any); got["named"] != "status-7" {
		t.Fatalf("嵌套默认值未使用业务编码器：%v", got)
	}
}

func TestTextScalarResponsesMatchPublishedContract(t *testing.T) {
	type orderInput struct {
		binding.Input
		Status submittedStatus `json:"status"`
	}
	value := editableStatus(7)
	row := statusEntry{Status: value}
	groups := statusGroups{Entry: row, Rows: []statusEntry{row}, Index: map[string]statusEntry{"x": row}, Array: [1]statusEntry{row}, Named: 7}
	appendedJSON, err := json.Marshal(appendedStatus(7))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"status":7}`), &groups.Optional); err != nil {
		t.Fatal(err)
	}
	fixtures := []struct {
		path    string
		handler any
		input   any
		body    string
	}{
		{"publish", func() publicStatus { return 7 }, nil, `"status-7"`},
		{"submit", func(in orderInput) submittedStatus { return in.Status }, map[string]any{"status": "7"}, `7`},
		{"both", func() symmetricStatus { return 7 }, nil, `"status-7"`},
		{"integer", func() int { return 7 }, nil, `7`},
		{"value", func() editableStatus { return value }, nil, `7`},
		{"pointer", func() *editableStatus { return &value }, nil, `"status-7"`},
		{"missing", func() *editableStatus { return nil }, nil, `null`},
		{"packed", func() []packedStatus { return []packedStatus{7} }, nil, `["status-7"]`},
		{"bytes", func() []byte { return []byte{7} }, nil, `"Bw=="`},
		{"appended", func() appendedStatus { return 7 }, nil, string(appendedJSON)},
		{"groups", func() statusGroups { return groups }, nil, `{"entry":{"status":7},"rows":[{"status":"status-7"}],"index":{"x":{"status":7}},"array":[{"status":7}],"optional":{"status":7},"named":"status-7"}`},
		{"pointed", func() *statusGroups { return &groups }, nil, `{"entry":{"status":"status-7"},"rows":[{"status":"status-7"}],"index":{"x":{"status":7}},"array":[{"status":"status-7"}],"optional":{"status":7},"named":"status-7"}`},
	}
	registry, err := openapi.NewRegistry(openapi3.Info{Title: "订单状态", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	host := testkit.New(t, testkit.Options{Register: func(app *framework.App) error {
		return app.RegisterRouteLoader(func(app *framework.App) error {
			for _, fixture := range fixtures {
				meta := openapi.Operation{Method: http.MethodPost, Path: "/" + fixture.path, OperationID: fixture.path}
				if err := openapi.Handle(app.Route(), registry, meta, fixture.handler); err != nil {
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
	for _, fixture := range fixtures {
		t.Run(fixture.path, func(t *testing.T) {
			path := "/" + fixture.path
			response, err := host.JSON(http.MethodPost, path, fixture.input)
			if err != nil || response.Code != http.StatusOK || response.Body.String() != fixture.body {
				t.Fatalf("实际响应与业务值不符：%v %v，期望 %s", response, err, fixture.body)
			}
			var wire any
			if err := json.Unmarshal(response.Body.Bytes(), &wire); err != nil {
				t.Fatal(err)
			}
			operation := spec.Paths.Value(path).Post
			schema := operation.Responses.Status(http.StatusOK).Value.Content["application/json"].Schema.Value
			if err := schema.VisitJSON(wire, openapi3.EnableJSONSchema2020()); err != nil {
				t.Errorf("已发布的契约拒绝实际业务响应：%v", err)
			}
			if schema.VisitJSON(true, openapi3.EnableJSONSchema2020()) == nil {
				t.Error("状态码响应不应接受与其编码无关的布尔值")
			}
			if fixture.path == "groups" {
				if got := schema.Properties["named"].Value.Default; got != "status-7" {
					t.Errorf("响应 Schema 应使用编码后的默认状态，实际 %v", got)
				}
			}
			if fixture.input != nil {
				request := operation.RequestBody.Value.Content["application/json"].Schema.Value
				if err := request.VisitJSON(fixture.input, openapi3.EnableJSONSchema2020()); err != nil {
					t.Errorf("已发布的请求契约拒绝实际绑定值：%v", err)
				}
			}
		})
	}
}
