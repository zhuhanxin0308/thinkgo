package configjson

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
)

// NonNegativeInt 读取 JSON 非负整数；浮点表示超出精确范围时拒绝。
func NonNegativeInt(raw interface{}) (int, error) {
	var value uint64
	switch typed := raw.(type) {
	case int:
		if typed < 0 {
			return 0, fmt.Errorf("不能为负数")
		}
		value = uint64(typed)
	case int64:
		if typed < 0 {
			return 0, fmt.Errorf("不能为负数")
		}
		value = uint64(typed)
	case uint:
		value = uint64(typed)
	case uint64:
		value = typed
	case float64:
		if math.IsNaN(typed) || math.IsInf(typed, 0) || typed < 0 || math.Trunc(typed) != typed || typed > 1<<53 {
			return 0, fmt.Errorf("必须是可精确表示的非负整数")
		}
		value = uint64(typed)
	case json.Number:
		parsed, err := strconv.ParseUint(string(typed), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("必须是非负整数: %w", err)
		}
		value = parsed
	default:
		return 0, fmt.Errorf("类型 %T 非法", raw)
	}
	if value > math.MaxInt {
		return 0, fmt.Errorf("超出当前平台 int 范围")
	}
	return int(value), nil
}
