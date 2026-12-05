//go:build goexperiment.jsonv2

package binding

import (
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"reflect"
	"testing"
)

type streamingList []int

func (streamingList) MarshalText() ([]byte, error) { return []byte("text"), nil }
func (*streamingList) MarshalJSONTo(enc *jsontext.Encoder) error {
	return enc.WriteToken(jsontext.Int(7))
}

func TestStreamSliceMethodOnlyRejectsEffectiveReceiver(t *testing.T) {
	input := reflect.TypeFor[Input]()
	for _, typ := range []reflect.Type{reflect.TypeFor[streamingList](), reflect.TypeFor[map[string]streamingList]()} {
		if _, _, err := Operation(input, typ, "list", http.StatusOK); err != nil {
			t.Errorf("%s: %v", typ, err)
		}
	}
	for _, typ := range []reflect.Type{reflect.TypeFor[*streamingList](), reflect.TypeFor[[]streamingList]()} {
		if _, _, err := Operation(input, typ, "list", http.StatusOK); !errors.Is(err, ErrDefinition) {
			t.Errorf("%s: %v", typ, err)
		}
	}
}

type streamingMap map[string]int

func (*streamingMap) MarshalJSONTo(enc *jsontext.Encoder) error {
	return enc.WriteToken(jsontext.Int(7))
}

type streamingArray [1]int

func (*streamingArray) MarshalJSONTo(enc *jsontext.Encoder) error {
	return enc.WriteToken(jsontext.Int(7))
}

func TestStreamMapArrayOnlyRejectEffectiveReceiver(t *testing.T) {
	input := reflect.TypeFor[Input]()
	for _, typ := range []reflect.Type{reflect.TypeFor[streamingMap](), reflect.TypeFor[map[string]streamingArray](), reflect.TypeFor[[1]streamingMap]()} {
		if _, _, err := Operation(input, typ, "collection", http.StatusOK); err != nil {
			t.Errorf("%s: %v", typ, err)
		}
	}
	for _, typ := range []reflect.Type{reflect.TypeFor[*streamingMap](), reflect.TypeFor[[]streamingArray](), reflect.TypeFor[*[1]streamingMap]()} {
		if _, _, err := Operation(input, typ, "collection", http.StatusOK); !errors.Is(err, ErrDefinition) {
			t.Errorf("%s: %v", typ, err)
		}
	}
}
