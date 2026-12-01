//go:build goexperiment.jsonv2

package context

import (
	"encoding"
	"encoding/json"
	"reflect"
)

// 新版标准库也识别追加文本接口。流式方法可按值回退，不能靠方法集视为已接管编码。
var jsonTimeEncoderTypes = [...]reflect.Type{
	reflect.TypeFor[json.Marshaler](),
	reflect.TypeFor[encoding.TextMarshaler](), reflect.TypeFor[encoding.TextAppender](),
}
