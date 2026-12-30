package configjson

import (
	"encoding/json"
	"math"
	"testing"
)

// TestReadConfigIntValueUsesStrictNonnegativeIntegerSemantics 验证连接池配置不截断小数或溢出整数。
func TestReadConfigIntValueUsesStrictNonnegativeIntegerSemantics(t *testing.T) {
	validCases := map[interface{}]int{
		int(0):             0,
		uint(8):            8,
		int(8):             8,
		int64(16):          16,
		float64(32):        32,
		json.Number("128"): 128,
		uint64(256):        256,
	}
	for raw, expected := range validCases {
		got, err := NonNegativeInt(raw)
		if err != nil || got != expected {
			t.Fatalf("合法整数 %#v 解析错误，期望 %d，实际 %d，错误 %v", raw, expected, got, err)
		}
	}
	invalidCases := []interface{}{
		-1,
		int64(-1),
		1.5,
		math.NaN(), math.Inf(1), float64(1<<53 + 2),
		"64",
		true,
		json.Number("1.5"),
		uint64(math.MaxInt) + 1,
	}
	for _, raw := range invalidCases {
		if got, err := NonNegativeInt(raw); err == nil {
			t.Fatalf("非法连接池整数 %#v 应返回错误，实际值为 %d", raw, got)
		}
	}
}
