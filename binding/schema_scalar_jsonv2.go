//go:build goexperiment.jsonv2

package binding

import (
	"encoding"
	jsonv2 "encoding/json/v2"
	"reflect"
)

func hasTextAppender(typ reflect.Type) bool {
	return typ.Implements(reflect.TypeFor[encoding.TextAppender]())
}

func hasStreamJSONEncoder(typ reflect.Type) bool {
	return typ.Implements(reflect.TypeFor[jsonv2.MarshalerTo]())
}
