package context

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"time"
)

var responseTimeMarshalers = jsonv2.MarshalToFunc(marshalResponseTime)

// MarshalJSON 将标准时间值写为 UTC，保留时间映射键并使用原生 JSON 字段与方法规则。
// 可传入标准库选项调整输出；业务编码器与框架的时间编码器共同生效。
func MarshalJSON(data any, options ...json.Options) ([]byte, error) {
	if len(options) == 0 {
		return jsonv2.Marshal(data, json.DefaultOptionsV1(), jsonv2.WithMarshalers(responseTimeMarshalers))
	}
	config := jsonv2.JoinOptions(options...)
	marshalers := responseTimeMarshalers
	if custom, ok := jsonv2.GetOption(config, jsonv2.WithMarshalers); ok && custom != nil {
		marshalers = jsonv2.JoinMarshalers(marshalers, custom)
	}
	return jsonv2.Marshal(data, json.DefaultOptionsV1(), config, jsonv2.WithMarshalers(marshalers))
}

// 对象中的偶数位置等待成员名。时间键保留原偏移，避免两个同刻的键变成同一个名称。
func marshalResponseTime(out *jsontext.Encoder, value time.Time) error {
	kind, length := out.StackIndex(out.StackDepth())
	if kind != jsontext.KindBeginObject || length%2 != 0 {
		value = value.UTC()
	}
	// 只关闭这一层的类型覆盖，让标准库继续处理当前字段的格式、转义和错误。
	return jsonv2.MarshalEncode(out, value, jsonv2.WithMarshalers(nil))
}
