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

type mapLabel map[string]int

func (m mapLabel) MarshalText() ([]byte, error) { return []byte(strconv.Itoa(m["n"])), nil }

type arrayLabel [2]int

func (a arrayLabel) MarshalText() ([]byte, error) { return []byte(strconv.Itoa(a[0] + a[1])), nil }

type mapInput map[string]int

func (m *mapInput) UnmarshalText(b []byte) error {
	n, err := strconv.Atoi(string(b))
	*m = mapInput{"n": n}
	return err
}

type arrayInput [2]int

func (a *arrayInput) UnmarshalText(b []byte) error {
	n, err := strconv.Atoi(string(b))
	*a = arrayInput{n, n}
	return err
}

type collectionDTO struct {
	binding.Input
	Labels mapLabel   `json:"labels" default:"{\"n\":2}"`
	Sum    arrayLabel `json:"sum" default:"[2,3]"`
	Map    mapInput   `json:"map" default:"7"`
	Array  arrayInput `json:"array" default:"9"`
}

type receiverMap map[string]int

func (*receiverMap) MarshalText() ([]byte, error) { return []byte("map"), nil }

type receiverArray [1]int

func (*receiverArray) MarshalText() ([]byte, error) { return []byte("array"), nil }

type collectionAddressDTO struct {
	Map      receiverMap              `json:"m"`
	Array    receiverArray            `json:"a"`
	Elements [1]receiverMap           `json:"elements"`
	Entry    map[string]receiverArray `json:"entry"`
}

func TestCollectionTextWireDirections(t *testing.T) {
	registry, err := openapi.NewRegistry(openapi3.Info{Title: "collections", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	x := collectionAddressDTO{Map: receiverMap{"n": 4}, Array: receiverArray{1}, Elements: [1]receiverMap{{"n": 3}}, Entry: map[string]receiverArray{"n": {2}}}
	host := testkit.New(t, testkit.Options{Register: func(app *framework.App) error {
		return app.RegisterRouteLoader(func(app *framework.App) error {
			for _, route := range []struct {
				name, verb string
				handle     any
			}{
				{"directions", http.MethodPost, func(in collectionDTO) collectionDTO { return in }},
				{"value", http.MethodGet, func() collectionAddressDTO { return x }},
				{"pointer", http.MethodGet, func() *collectionAddressDTO { return &x }},
			} {
				if err := openapi.Handle(app.Route(), registry, openapi.Operation{Method: route.verb, Path: "/" + route.name, OperationID: route.name}, route.handle); err != nil {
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
	decode := func(s string) any {
		t.Helper()
		var x any
		if err := json.Unmarshal([]byte(s), &x); err != nil {
			t.Fatal(err)
		}
		return x
	}
	input := decode(`{"labels":{"n":3},"sum":[4,5],"map":"6","array":"7"}`)
	response := `{"labels":"3","sum":"9","map":{"n":6},"array":[7,7]}`
	value := `{"m":{"n":4},"a":[1],"elements":[{"n":3}],"entry":{"n":[2]}}`
	pointer := `{"m":"map","a":"array","elements":["map"],"entry":{"n":[2]}}`
	post := spec.Paths.Value("/directions").Post
	reqSchema := post.RequestBody.Value.Content["application/json"].Schema.Value
	if err := reqSchema.VisitJSON(input, openapi3.EnableJSONSchema2020()); err != nil {
		t.Fatal(err)
	}
	if err := reqSchema.VisitJSON(decode(response), openapi3.EnableJSONSchema2020()); err == nil {
		t.Fatal("request accepts response-shaped fields")
	}
	for _, tc := range []struct {
		path  string
		input any
		want  string
		wrong any
	}{
		{"directions", input, response, input}, {"directions", map[string]any{}, `{"labels":"2","sum":"5","map":{"n":7},"array":[9,9]}`, input},
		{"value", nil, value, decode(pointer)}, {"pointer", nil, pointer, decode(value)},
	} {
		t.Run(tc.path, func(t *testing.T) {
			verb := http.MethodGet
			op := spec.Paths.Value("/" + tc.path).Get
			if tc.input != nil {
				verb = http.MethodPost
				op = post
			}
			resp, err := host.JSON(verb, "/"+tc.path, tc.input)
			if err != nil {
				t.Fatal(err)
			}
			if resp.Code != 200 {
				t.Fatalf("HTTP %d: %s", resp.Code, resp.Body.String())
			}
			wire := decode(resp.Body.String())
			if !reflect.DeepEqual(wire, decode(tc.want)) {
				t.Fatalf("wire=%s, want %s", resp.Body.String(), tc.want)
			}
			s := op.Responses.Status(200).Value.Content["application/json"].Schema.Value
			if err := s.VisitJSON(wire, openapi3.EnableJSONSchema2020()); err != nil {
				t.Errorf("wire rejected: %v", err)
			}
			if err := s.VisitJSON(tc.wrong, openapi3.EnableJSONSchema2020()); err == nil {
				t.Error("accepted opposite wire representation")
			}
		})
	}
	props := post.Responses.Status(200).Value.Content["application/json"].Schema.Value.Properties
	for key, want := range decode(`{"labels":"2","sum":"5","map":{"n":7},"array":[9,9]}`).(map[string]any) {
		if got := props[key].Value.Default; !reflect.DeepEqual(got, want) {
			t.Errorf("%s default=%v want %v", key, got, want)
		}
	}
}

type recursiveTextIndex map[string]recursiveTextIndex

func (recursiveTextIndex) MarshalText() ([]byte, error) { return []byte("opaque"), nil }

type invalidKeyMap map[int]int

func (invalidKeyMap) MarshalText() ([]byte, error) { return []byte("opaque"), nil }

func TestOneWayCollectionStillChecksUnsupportedElementContract(t *testing.T) {
	for _, typ := range []reflect.Type{reflect.TypeFor[recursiveTextIndex](), reflect.TypeFor[invalidKeyMap]()} {
		if _, _, err := binding.Operation(reflect.TypeFor[binding.Input](), typ, "collections", http.StatusOK); !errors.Is(err, binding.ErrDefinition) {
			t.Errorf("%s: %v", typ, err)
		}
	}
}
