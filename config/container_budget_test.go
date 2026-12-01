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

// 同一份平坦配置经动态或强类型入口写入时，根和每个整数或 nil 各占一个节点。
func TestSetChargesEachInputNodeOnce(t *testing.T) {
	count := snapshot.MaxNodes - 1
	dynamic := make([]any, count)
	for i := range dynamic {
		dynamic[i] = i
	}
	for _, tc := range []struct {
		name   string
		fits   any
		excess any
	}{
		{"动态整数", dynamic, append(dynamic, count)},
		{"强类型整数", make([]int, count), make([]int, count+1)},
		{"空成员", make([]any, count), make([]any, count+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := NewConfig()
			if err := cfg.Set("samples", tc.fits); err != nil {
				t.Fatalf("恰好达到节点上限的配置应可写入: %v", err)
			}
			if err := cfg.Set("samples", tc.excess); !errors.Is(err, ErrConfigSnapshotNodeLimit) || !errors.Is(err, ErrConfigUnsupportedValue) || !reflect.DeepEqual(cfg.Get("samples"), tc.fits) {
				t.Errorf("多一个节点应拒绝整次更新并保留原配置: %v", err)
			}
		})
	}
}

// 动态共享分支按展开次数计费，反射分支也必须使用同一个剩余预算。
func TestConfigMixedBranchBudget(t *testing.T) {
	shared := map[string]any{"items": []int{1, 2}}
	graph := []any{shared, shared}
	const nodes = 1 + 2*(1+1+2)
	for _, budget := range []int{nodes - 1, nodes} {
		n := configInputNormalizer{remaining: budget}
		out, err := n.normalize(graph, 0, "$")
		if budget < nodes {
			if !errors.Is(err, ErrConfigUnsupportedValue) {
				t.Fatalf("两次展开同一分支应消耗两份预算: %v", err)
			}
			continue
		}
		if err != nil || n.remaining != 0 || !reflect.DeepEqual(out, graph) {
			t.Fatalf("混合分支未准确消耗 %d 个节点: 剩余 %d, %v", nodes, n.remaining, err)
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
