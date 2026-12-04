//go:build goexperiment.jsonv2

package openapi_test

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"net/http"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/binding"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
)

type streamingLabelCode struct {
	Text string `json:"text"`
}

func (code streamingLabelCode) MarshalText() ([]byte, error) { return []byte(code.Text), nil }

func (code streamingLabelCode) MarshalJSONTo(enc *jsontext.Encoder) error {
	type object streamingLabelCode
	return jsonv2.MarshalEncode(enc, object(code))
}

func TestTextStructDoesNotOverrideStreamingJSON(t *testing.T) {
	registry, err := openapi.NewRegistry(openapi3.Info{Title: "物流标签", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := openapi.RegisterTyped[binding.Input, streamingLabelCode](registry, http.MethodGet, "/streaming-label", "streaming-label", http.StatusOK); err != nil {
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
	data, err := json.Marshal(streamingLabelCode{Text: "EU"})
	if err != nil || string(data) != `{"text":"EU"}` {
		t.Fatalf("MarshalJSONTo 应优先于 MarshalText: %s %v", data, err)
	}
	var actual any
	if err := json.Unmarshal(data, &actual); err != nil {
		t.Fatal(err)
	}
	schema := spec.Paths.Value("/streaming-label").Get.Responses.Status(http.StatusOK).Value.Content["application/json"].Schema.Value
	if !schema.Type.Is("object") || schema.VisitJSON(actual, openapi3.EnableJSONSchema2020()) != nil {
		t.Fatalf("旧有对象 Schema 不应被错误投影为字符串: %#v", schema)
	}
}
