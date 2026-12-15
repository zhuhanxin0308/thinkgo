package cachevalue

import (
	"encoding/json"
	"math"
	"strconv"

	"github.com/zhuhanxin0308/thinkgo/v3/cache/contract"
)

// DecodeJSON 先保留数字原文，只把能够按原文往返的值恢复为文件和 Redis 惯用的 float64。
// 数据库有独立的类型约定，仍直接使用 DecodeCounterJSON。
func DecodeJSON(raw []byte) (interface{}, error) {
	value, err := contract.DecodeCounterJSON(raw)
	if err != nil {
		return nil, err
	}
	return restoreJSONNumbers(value, false), nil
}

func restoreJSONNumbers(value interface{}, nested bool) interface{} {
	switch v := value.(type) {
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return v
		}
		if f == math.Trunc(f) {
			// 整数必须逐位相等，防止小数或指数写法经舍入后成为合法计数。
			if strconv.FormatFloat(f, 'f', 0, 64) != v.String() {
				return v
			}
			// 嵌套值写回时不经过 ExactFloat，大整数还须核对 JSON 最短表示。
			if !nested || math.Abs(f) <= maxExactFloatInteger {
				return f
			}
		}
		if encoded, err := json.Marshal(f); err == nil && string(encoded) == v.String() {
			return f
		}
	case []interface{}:
		for i, item := range v {
			v[i] = restoreJSONNumbers(item, true)
		}
	case map[string]interface{}:
		for key, item := range v {
			v[key] = restoreJSONNumbers(item, true)
		}
	}
	return value
}
