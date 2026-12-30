package httpconfig

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
)

// integer 保留各配置项的字段名，只接受当前平台 int 能精确表示的整数。
func integer(section string, values map[string]interface{}, key string, fallback int) (int, error) {
	raw, exists := values[key]
	if !exists {
		return fallback, nil
	}
	switch value := raw.(type) {
	case int:
		return value, nil
	case int64:
		if value > int64(math.MaxInt) || value < int64(math.MinInt) {
			return 0, fmt.Errorf("%s.%s 超出整数范围", section, key)
		}
		return int(value), nil
	case json.Number:
		parsed, err := strconv.ParseInt(value.String(), 10, strconv.IntSize)
		if err != nil {
			return 0, fmt.Errorf("%s.%s 必须是整数", section, key)
		}
		return int(parsed), nil
	default:
		return 0, fmt.Errorf("%s.%s 必须是整数", section, key)
	}
}
