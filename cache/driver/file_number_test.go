package driver

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"testing"
)

func TestFileExactNumericCounters(t *testing.T) {
	file, _ := newTestFileDriver(t)
	for _, tc := range []struct {
		value interface{}
		want  int64
	}{
		{float32(1 << 30), 1 << 30},
		{float64(-1 << 60), -1 << 60},
		{float64(math.MinInt64), math.MinInt64},
	} {
		if err := file.Set("counter", tc.value, 0); err != nil {
			t.Fatal(err)
		}
		if got, found, err := file.Get("counter"); err != nil || !found || got != float64(tc.want) {
			t.Errorf("%T(%d) 读取为 %#v，命中=%t，错误=%v", tc.value, tc.want, got, found, err)
		}
		if got, err := file.Inc("counter", 1); err != nil || got != tc.want+1 {
			t.Errorf("%T(%d) 递增后为 %d，错误=%v", tc.value, tc.want, got, err)
		}
		if got, err := file.Dec("counter", 1); err != nil || got != tc.want {
			t.Errorf("%T(%d) 递减后为 %d，错误=%v", tc.value, tc.want, got, err)
		}
	}
}

// 普通小数沿用 float64，不能精确往返的数字在嵌套容器和原子回调中仍保留原文。
func TestFileNumbersAcrossAtomicUpdates(t *testing.T) {
	file, _ := newTestFileDriver(t)
	nested := map[string]interface{}{"values": []interface{}{float64(42), 1.5, 0.1, json.Number("1e400"), json.Number("9007199254740993")}}
	for _, value := range []interface{}{json.Number("1.0000000000000001"), json.Number("1e400"), json.Number("1e-400"), nested} {
		if err := file.Set("value", value, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := file.Inc("value", 1); !errors.Is(err, ErrInvalidCounterValue) {
			t.Errorf("计数未拒绝 %#v，错误=%v", value, err)
		}
		if err := file.UpdatePreserveTTL("value", func(got interface{}, found bool) (interface{}, bool, error) {
			if !found || !reflect.DeepEqual(got, value) {
				t.Errorf("原子回调读到 %#v，预期 %#v", got, value)
			}
			return got, false, nil
		}); err != nil {
			t.Errorf("原子更新失败，错误=%v", err)
		}
		if got, found, err := file.Get("value"); err != nil || !found || !reflect.DeepEqual(got, value) {
			t.Errorf("原子更新后得到 %#v，预期 %#v，错误=%v", got, value, err)
		}
	}
}
