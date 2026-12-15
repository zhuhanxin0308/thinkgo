package cachevalue

import (
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
)

const (
	// IntegerEncoding 标识精确整数的类型，不依赖缓存后端或并发提交协议。
	IntegerEncoding        = "integer:"
	maxExactFloat32Integer = 1 << 24
	maxExactFloatInteger   = 1 << 53
)

// ErrInvalidEncoding 表示整数类型标记、文本或平台范围不合法。
var ErrInvalidEncoding = errors.New("缓存精确整数编码无效")

// 超过连续整数范围的有限浮点数都没有小数部分。用完整十进制整数写入 JSON，
// 避免最短表示在按其他位宽或按整数读取时改变计数基值。
type integralFloat[T float32 | float64] struct{ Value T }

func (n integralFloat[T]) MarshalJSON() ([]byte, error) {
	return strconv.AppendFloat(nil, float64(n.Value), 'f', 0, 64), nil
}

// ExactFloat 只改变有精度风险的浮点数的序列化方式，不新增持久化类型标记。
func ExactFloat(value interface{}) interface{} {
	switch n := value.(type) {
	case float32:
		if math.Abs(float64(n)) > maxExactFloat32Integer && !math.IsInf(float64(n), 0) {
			return integralFloat[float32]{n}
		}
	case float64:
		if math.Abs(n) > maxExactFloatInteger && !math.IsInf(n, 0) {
			return integralFloat[float64]{n}
		}
	}
	return value
}

// ValidateNumber 拒绝 JSON 数字的空值与非法语法，普通值交由后端编码器验证。
func ValidateNumber(value interface{}) error {
	number, ok := value.(json.Number)
	if !ok {
		return nil
	}
	if number.String() == "" {
		return errors.New("JSON 数字不能为空")
	}
	_, err := json.Marshal(number)
	return err
}

// EncodeInteger 为可能被 JSON 浮点解码改变类型或精度的整数保存原类型与十进制文本。
func EncodeInteger(value interface{}) (interface{}, string) {
	switch typed := value.(type) {
	case int:
		if int64(typed) > maxExactFloatInteger || int64(typed) < -maxExactFloatInteger {
			return strconv.FormatInt(int64(typed), 10), IntegerEncoding + "int"
		}
	case int64:
		return strconv.FormatInt(typed, 10), IntegerEncoding + "int64"
	case uint:
		if uint64(typed) > maxExactFloatInteger {
			return strconv.FormatUint(uint64(typed), 10), IntegerEncoding + "uint"
		}
	case uint64:
		return strconv.FormatUint(typed, 10), IntegerEncoding + "uint64"
	case float32, float64:
		return ExactFloat(typed), ""
	case json.Number:
		if validJSONInteger(typed.String()) {
			if _, err := strconv.ParseInt(typed.String(), 10, 64); err == nil {
				return typed.String(), IntegerEncoding + "json-number"
			}
			return typed.String(), IntegerEncoding + "json-number-wide"
		}
	}
	return value, ""
}

// DecodeInteger 校验编码后恢复类型，不能把损坏文本或架构溢出静默转成其他数值。
func DecodeInteger(value interface{}, encoding string) (interface{}, error) {
	if encoding == "" {
		// 内存后端没有经过 JSON 序列化，直接还原输入的浮点类型。
		switch n := value.(type) {
		case integralFloat[float32]:
			return n.Value, nil
		case integralFloat[float64]:
			return n.Value, nil
		}
		return value, nil
	}
	text, ok := value.(string)
	if !ok || !strings.HasPrefix(encoding, IntegerEncoding) || !validJSONInteger(text) {
		return nil, ErrInvalidEncoding
	}
	kind := strings.TrimPrefix(encoding, IntegerEncoding)
	switch kind {
	case "json-number-wide":
		return json.Number(text), nil
	case "int", "int64", "json-number":
		parsed, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return nil, ErrInvalidEncoding
		}
		switch kind {
		case "int":
			if strconv.IntSize == 32 && (parsed < math.MinInt32 || parsed > math.MaxInt32) {
				return nil, ErrInvalidEncoding
			}
			return int(parsed), nil
		case "json-number":
			return json.Number(text), nil
		default:
			return parsed, nil
		}
	case "uint", "uint64":
		parsed, err := strconv.ParseUint(text, 10, 64)
		if err != nil || kind == "uint" && strconv.IntSize == 32 && parsed > math.MaxUint32 {
			return nil, ErrInvalidEncoding
		}
		if kind == "uint" {
			return uint(parsed), nil
		}
		return parsed, nil
	default:
		return nil, ErrInvalidEncoding
	}
}

func validJSONInteger(text string) bool {
	return !strings.ContainsAny(text, ".eE") && ValidateNumber(json.Number(text)) == nil
}
