package openapi_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	framework "github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/binding"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
	"github.com/zhuhanxin0308/thinkgo/v3/testkit"
)

type displayList []int

func (list displayList) MarshalText() ([]byte, error) { return []byte(strconv.Itoa(len(list))), nil }

type inputList []int

func (list *inputList) UnmarshalText(raw []byte) error {
	n, err := strconv.Atoi(string(raw))
	if err == nil {
		*list = inputList{n}
	}
	return err
}

type inputBytes []byte

func (list *inputBytes) UnmarshalText(raw []byte) error {
	*list = append(inputBytes(nil), raw...)
	return nil
}

type displayBytes []byte

func (list displayBytes) MarshalText() ([]byte, error) { return []byte("bytes:" + string(list)), nil }

type pointerList []int

func (*pointerList) MarshalText() ([]byte, error) { return []byte("pointed"), nil }

type listInput struct {
	binding.Input
	Raw    inputList   `json:"raw"`
	Values displayList `json:"values"`
}
type listDefaults struct {
	Encoded displayList  `json:"encoded" default:"[4,5]" validate:"length:2"`
	Decoded inputList    `json:"decoded" default:"12" validate:"length:2"`
	Bytes   inputBytes   `json:"bytes" default:"GO"`
	Label   displayBytes `json:"label" default:"R08="`
}

func TestNamedSliceResponseMatchesWire(t *testing.T) {
	registry, err := openapi.NewRegistry(openapi3.Info{Title: "lists", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	ptr := pointerList{9}
	input := map[string]any{"raw": "23", "values": []any{float64(4), float64(5)}}
	cases := []struct {
		path    string
		handler any
		input   any
		body    string
		wrong   any
	}{
		{"encoded", func() displayList { return displayList{7, 8} }, nil, `"2"`, []any{}},
		{"encodedNil", func() displayList { return nil }, nil, `"0"`, nil},
		{"nilPointer", func() *displayList { return nil }, nil, `null`, []any{}},
		{"submitted", func(in listInput) inputList { return append(in.Raw, in.Values...) }, input, `[23,4,5]`, "23"},
		{"decodedNil", func() inputList { return nil }, nil, `null`, "23"},
		{"encodedBytes", func() displayBytes { return displayBytes("GO") }, nil, `"bytes:GO"`, nil},
		{"decodedBytes", func() inputBytes { return inputBytes("GO") }, nil, `"R08="`, []any{}},
		{"plain", func() []int { return []int{8} }, nil, `[8]`, "8"},
		{"pointerValue", func() pointerList { return ptr }, nil, `[9]`, "pointed"},
		{"pointerAddress", func() *pointerList { return &ptr }, nil, `"pointed"`, []any{}},
		{"pointerSlice", func() []pointerList { return []pointerList{ptr} }, nil, `["pointed"]`, []any{[]any{float64(9)}}},
	}
	host := testkit.New(t, testkit.Options{Register: func(app *framework.App) error {
		return app.RegisterRouteLoader(func(app *framework.App) error {
			for _, c := range cases {
				method := http.MethodGet
				if c.input != nil {
					method = http.MethodPost
				}
				if err := openapi.Handle(app.Route(), registry, openapi.Operation{Method: method, Path: "/" + c.path, OperationID: c.path}, c.handler); err != nil {
					return err
				}
			}
			return nil
		})
	}})
	doc, err := registry.JSON(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	spec, err := openapi3.NewLoader().LoadFromData(doc)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			path := "/" + c.path
			method := http.MethodGet
			op := spec.Paths.Value(path).Get
			if c.input != nil {
				method = http.MethodPost
				op = spec.Paths.Value(path).Post
				in := op.RequestBody.Value.Content["application/json"].Schema.Value
				if err := in.VisitJSON(c.input, openapi3.EnableJSONSchema2020()); err != nil {
					t.Fatalf("request schema: %v", err)
				}
			}
			resp, err := host.JSON(method, path, c.input)
			if err != nil || resp.Code != 200 || resp.Body.String() != c.body {
				t.Fatalf("wire response: %v, %v; want %s", resp, err, c.body)
			}
			var wire any
			if err := json.Unmarshal(resp.Body.Bytes(), &wire); err != nil {
				t.Fatal(err)
			}
			schema := op.Responses.Status(http.StatusOK).Value.Content["application/json"].Schema.Value
			if err := schema.VisitJSON(wire, openapi3.EnableJSONSchema2020()); err != nil {
				t.Errorf("response schema rejects real body %s: %v", c.body, err)
			}
			if err := schema.VisitJSON(c.wrong, openapi3.EnableJSONSchema2020()); err == nil {
				t.Errorf("response schema accepts wrong shape: %#v", c.wrong)
			}
		})
	}
}

func TestNamedSliceResponseDefaults(t *testing.T) {
	registry, err := openapi.NewRegistry(openapi3.Info{Title: "lists", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := openapi.RegisterTyped[binding.Input, listDefaults](registry, http.MethodGet, "/lists", "lists", http.StatusOK); err != nil {
		t.Fatal(err)
	}
	doc, err := registry.JSON(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	spec, err := openapi3.NewLoader().LoadFromData(doc)
	if err != nil {
		t.Fatal(err)
	}
	fields := spec.Paths.Value("/lists").Get.Responses.Status(200).Value.Content["application/json"].Schema.Value.Properties
	for key, want := range map[string]any{"encoded": "2", "decoded": []any{float64(12)}, "bytes": "R08=", "label": "bytes:GO"} {
		field := fields[key].Value
		if !reflect.DeepEqual(field.Default, want) {
			t.Errorf("%s default: %#v, want %#v", key, field.Default, want)
		}
		if err := field.VisitJSON(want, openapi3.EnableJSONSchema2020()); err != nil {
			t.Errorf("%s rejects encoded default: %v", key, err)
		}
	}
}

type explicitJSONList []int

func (explicitJSONList) MarshalText() ([]byte, error) { return []byte("text"), nil }
func (explicitJSONList) MarshalJSON() ([]byte, error) { return []byte("7"), nil }

func TestNamedSliceCustomJSONStillRequiresExplicitContract(t *testing.T) {
	registry, err := openapi.NewRegistry(openapi3.Info{Title: "lists", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	err = openapi.RegisterTyped[binding.Input, explicitJSONList](registry, http.MethodGet, "/lists", "lists", http.StatusOK)
	if !errors.Is(err, binding.ErrDefinition) {
		t.Fatalf("custom JSON codec: %v", err)
	}
}
