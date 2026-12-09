package openapi_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	framework "github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/binding"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
	"github.com/zhuhanxin0308/thinkgo/v3/testkit"
)

type requestOnlyHeaderDTO struct {
	binding.Input
	Trace string `header:"X-Trace" json:"-" validate:"required"`
	Value string `json:"value"`
}

func TestRequestOnlyHeaderIsOmittedFromTypedResponse(t *testing.T) {
	registry, err := openapi.NewRegistry(openapi3.Info{Title: "Request-only header", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	const path = "/echo"
	host := testkit.New(t, testkit.Options{Register: func(app *framework.App) error {
		return app.RegisterRouteLoader(func(app *framework.App) error {
			return openapi.Handle(app.Route(), registry, openapi.Operation{
				Method: http.MethodPost, Path: path, OperationID: "echo",
			}, func(input requestOnlyHeaderDTO) requestOnlyHeaderDTO {
				if input.Trace == "ordinary-demo" {
					input.Value += "-bound"
				}
				return input
			})
		})
	}})

	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"value":"hello"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Trace", "ordinary-demo")
	resp, err := host.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body) != 1 || body["value"] != "hello-bound" {
		t.Fatalf("header not bound or ignored field serialized: %#v", body)
	}

	data, err := registry.JSON(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	doc, err := openapi3.NewLoader().LoadFromData(data)
	if err != nil {
		t.Fatal(err)
	}
	item := doc.Paths.Value(path)
	if item == nil || item.Post == nil {
		t.Fatal("typed POST missing")
	}
	op := item.Post
	header := op.Parameters.GetByInAndName("header", "X-Trace")
	if header == nil || !header.Required || header.Schema == nil || header.Schema.Value == nil || !header.Schema.Value.Type.Is("string") {
		t.Fatal("required request header missing from generated OpenAPI")
	}
	response := op.Responses.Status(http.StatusOK)
	if response == nil || response.Value == nil {
		t.Fatal("successful response missing from generated OpenAPI")
	}
	media := response.Value.Content["application/json"]
	if media == nil || media.Schema == nil || media.Schema.Value == nil {
		t.Fatal("successful response missing its JSON schema")
	}
	schema := media.Schema.Value
	if len(schema.Properties) != 1 || schema.Properties["value"] == nil {
		t.Fatalf("response properties should only contain the JSON field: %#v", schema.Properties)
	}
	if err := schema.VisitJSON(body, openapi3.EnableJSONSchema2020()); err != nil {
		t.Fatalf("response body does not match contract: %v", err)
	}
}
