//go:build !goexperiment.jsonv2

package context

import (
	"encoding"
	"encoding/json"
	"reflect"
)

const jsonTimeZeroBeforeEmpty = false

func skipsNamedPrivateJSONTimeField(reflect.StructField) bool { return false }

func jsonTimeRawFallback(reflect.StructField, reflect.Type) bool { return false }

func jsonTimeCanStream(reflect.Type) bool { return false }

var jsonTimeEncoderTypes = [...]reflect.Type{
	reflect.TypeFor[json.Marshaler](), reflect.TypeFor[encoding.TextMarshaler](),
}
