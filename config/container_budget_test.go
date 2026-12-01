package config

import (
	"errors"
	"reflect"
	"strconv"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/snapshot"
)

func TestDynamicContainerBudgetBeforeAllocation(t *testing.T) {
	for _, input := range []any{map[string]any{"a": nil, "b": nil, "c": nil}, []any{nil, nil, nil}} {
		normalizer := configInputNormalizer{remaining: 3}
		_, err := normalizer.normalize(input, 0, "$")
		if !errors.Is(err, ErrConfigUnsupportedValue) || normalizer.remaining != 2 {
			t.Errorf("%T 应在复制成员前拒绝，剩余=%d 错误=%v", input, normalizer.remaining, err)
		}
		normalizer = configInputNormalizer{remaining: 4}
		copy, err := normalizer.normalize(input, 0, "$")
		if err != nil || !reflect.DeepEqual(input, copy) || normalizer.remaining != 0 {
			t.Errorf("%T 恰好用尽预算应成功: %#v %v", input, copy, err)
		}
	}
	cfg := NewConfig()
	if err := cfg.Set("setting", "old"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("setting", make([]int, snapshot.MaxNodes)); !errors.Is(err, ErrConfigUnsupportedValue) || cfg.GetString("setting") != "old" {
		t.Fatalf("超预算不应改变已发布配置: %v", err)
	}
}

func BenchmarkRejectOversizedTypedConfig(b *testing.B) {
	for _, count := range []int{snapshot.MaxNodes * 2, snapshot.MaxNodes * 4} {
		b.Run(strconv.Itoa(count), func(b *testing.B) {
			cfg := NewConfig()
			value := make([]int64, count)
			b.ReportAllocs()
			for b.Loop() {
				if err := cfg.Set("samples", value); !errors.Is(err, ErrConfigUnsupportedValue) {
					b.Fatal(err)
				}
			}
		})
	}
}
