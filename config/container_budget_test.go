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

func TestConfigSnapshotLogicalNodeBudget(t *testing.T) {
	// 根和三个叶子恰好四个节点，表示形式不能改变同一列表的容量。
	for _, value := range []any{[]any{1, 2, 3}, []int{1, 2, 3}, []any{nil, nil, nil}, []any{[1]int{1}, nil}} {
		for _, budget := range []int{3, 4} {
			normalizer := configInputNormalizer{remaining: budget}
			result, err := normalizer.normalize(value, 0, "$")
			if budget == 3 {
				if !errors.Is(err, ErrConfigUnsupportedValue) {
					t.Fatalf("%T 超过预算未被拒绝: %v", value, err)
				}
			} else if err != nil || !reflect.DeepEqual(result, value) || normalizer.remaining != 0 {
				t.Fatalf("%T 恰好达到预算应成功: 剩余=%d 错误=%v", value, normalizer.remaining, err)
			}
		}
	}
	cfg := NewConfig()
	value := make([]int, snapshot.MaxNodes-1)
	if err := cfg.Set("samples", value); err != nil {
		t.Fatalf("公开入口必须接受恰好达到快照预算的列表: %v", err)
	}
	type large [snapshot.MaxNodes]byte
	for _, tooLarge := range []any{append(value, 1), struct{ hidden large }{}, map[large]int{{}: 1}} {
		err := cfg.Set("samples", tooLarge)
		if !errors.Is(err, ErrConfigUnsupportedValue) || !errors.Is(err, snapshot.ErrNodeLimit) || !reflect.DeepEqual(cfg.Get("samples"), value) {
			t.Fatalf("%T 被拒绝后应保留已发布的完整列表: %v", tooLarge, err)
		}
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
