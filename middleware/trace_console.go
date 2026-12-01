package middleware

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// consoleMaxSafeInteger 对应 JavaScript binary64 可连续精确表示的最大整数 2^53-1。
const consoleMaxSafeInteger = "9007199254740991"

// marshalConsoleTraceFields 首次编码即逐变量缓存结果，隔离错误且不重复执行业务编码器。
func marshalConsoleTraceFields(info map[string]interface{}) []byte {
	if info == nil {
		return []byte("null")
	}
	fields := make(map[string]json.RawMessage, len(info))
	for key, value := range info {
		if key == "vars" {
			if variables, ok := value.(map[string]interface{}); ok {
				encodedVariables := make(map[string]json.RawMessage, len(variables))
				for name, variable := range variables {
					encodedVariables[name] = marshalConsoleTraceField(variable)
				}
				value = encodedVariables
			}
		}
		fields[key] = marshalConsoleTraceField(value)
	}
	// 所有值均已转换为合法 RawMessage，剩余的字符串键编码不会失败。
	encoded, _ := json.Marshal(fields)
	return encoded
}

func marshalConsoleTraceField(value interface{}) json.RawMessage {
	encoded, err := json.Marshal(value)
	if err == nil {
		return encoded
	}
	// 不调用业务 Stringer，也不把编码器错误中的业务值写入替代文本。
	encoded, _ = json.Marshal(fmt.Sprintf("[无法转换为 JSON 的调试值：%T]", value))
	return encoded
}

// quoteConsoleUnsafeIntegers 只改写合法 JSON 中超安全范围的整数 token，字符串与浮点表示保持原样。
// 转为十进制字符串发生在浏览器解析之前，因此不会先舍入再尝试恢复。
func quoteConsoleUnsafeIntegers(encoded []byte) []byte {
	var output []byte
	last := 0
	for index := 0; index < len(encoded); {
		switch current := encoded[index]; {
		case current == '"':
			index++
			for index < len(encoded) {
				character := encoded[index]
				index++
				if character == '\\' {
					index++
				} else if character == '"' {
					break
				}
			}
		case current == '-' || current >= '0' && current <= '9':
			start := index
			integer := true
			for index < len(encoded) {
				character := encoded[index]
				if character == '.' || character == 'e' || character == 'E' {
					integer = false
				} else if character != '-' && character != '+' && (character < '0' || character > '9') {
					break
				}
				index++
			}
			digits := bytes.TrimPrefix(encoded[start:index], []byte{'-'})
			unsafe := len(digits) > len(consoleMaxSafeInteger) || len(digits) == len(consoleMaxSafeInteger) && string(digits) > consoleMaxSafeInteger
			if integer && unsafe {
				output = append(output, encoded[last:start]...)
				output = append(output, '"')
				output = append(output, encoded[start:index]...)
				output = append(output, '"')
				last = index
			}
		default:
			index++
		}
	}
	if output == nil {
		return encoded
	}
	return append(output, encoded[last:]...)
}
