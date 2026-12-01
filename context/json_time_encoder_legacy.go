//go:build !goexperiment.jsonv2

package context

import (
	"encoding"
	"encoding/json"
	"reflect"
)

var jsonTimeEncoderTypes = [...]reflect.Type{
	reflect.TypeFor[json.Marshaler](), reflect.TypeFor[encoding.TextMarshaler](),
}
