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

func jsonTimeStreamsValue(reflect.Value) bool { return false }

func jsonTimeKeepsStream(reflect.Value) bool { return false }

// 旧版不识别 format，直接让它逐项读取原标签，后面的省略选项仍然有效。
func jsonTimeProbeTag(tag reflect.StructTag) reflect.StructTag { return tag }

var jsonTimeEncoderTypes = [...]reflect.Type{
	reflect.TypeFor[json.Marshaler](), reflect.TypeFor[encoding.TextMarshaler](),
}
