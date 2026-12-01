//go:build !goexperiment.jsonv2

package binding

import "reflect"

// 旧版 JSON 编码器只识别 MarshalText 和 MarshalJSON。
func hasTextAppender(reflect.Type) bool      { return false }
func hasStreamJSONEncoder(reflect.Type) bool { return false }
