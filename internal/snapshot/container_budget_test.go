package snapshot

import (
	"errors"
	"reflect"
	"testing"
)

func TestContainerBudgetBeforeCopy(t *testing.T) {
	for _, value := range []any{[]int{1, 2, 3}, map[int]int{1: 1, 2: 2, 3: 3}, [3]int{1, 2, 3}} {
		budget := 3
		if _, err := CopyAtWithBudget(value, 0, nil, &budget); !errors.Is(err, ErrUnsupportedValue) || budget != 2 {
			t.Errorf("%T 已知三个成员无法放入剩余两节点，应在复制成员前拒绝: 剩余=%d 错误=%v", value, budget, err)
		}
		budget = 4
		copied, err := CopyAtWithBudget(value, 0, nil, &budget)
		if err != nil || !reflect.DeepEqual(copied, value) || budget != 0 {
			t.Errorf("%T 恰好用尽预算时应复制成功: %#v 剩余=%d 错误=%v", value, copied, budget, err)
		}
	}
	// 第二次遇到同一已复制的切片视图时，只消耗访问节点，不能重新按长度收费。
	shared := []int{1, 2, 3}
	budget := 6
	value, err := CopyAtWithBudget([2][]int{shared, shared}, 0, nil, &budget)
	if err != nil || budget != 0 {
		t.Fatalf("共享切片的重复访问被重复收费: %v 剩余=%d", err, budget)
	}
	copy := value.([2][]int)
	if &copy[0][0] != &copy[1][0] || &copy[0][0] == &shared[0] {
		t.Fatal("副本内部应保留共享，且独立于原切片")
	}
}

// 同一不可变数组处于公开字段、私有字段或映射的键值位置时，应有相同的展开成本。
func TestBudgetIncludesImmutableDescendants(t *testing.T) {
	type leaf struct{ code int }
	data := [2]leaf{{1}, {2}}
	for _, tc := range []struct {
		value any
		nodes int
	}{
		{struct{ Data int }{3}, 2},
		{struct{ data int }{3}, 2},
		{struct{ Data [2]leaf }{data}, 6},
		{struct{ data [2]leaf }{data}, 6},
		{map[int][2]leaf{0: data}, 6},
		{map[[2]leaf]int{data: 0}, 6},
	} {
		budget := tc.nodes - 1
		if out, err := CopyAtWithBudget(tc.value, 0, nil, &budget); out != nil || !errors.Is(err, ErrUnsupportedValue) {
			t.Errorf("少一个节点时应拒绝 %T: %v, %v", tc.value, out, err)
		}
		budget = tc.nodes
		out, err := CopyAtWithBudget(tc.value, 0, nil, &budget)
		if err != nil || budget != 0 || !reflect.DeepEqual(out, tc.value) {
			t.Errorf("恰好足够复制 %T 时应保留类型和值: 剩余 %d, %v", tc.value, budget, err)
		}
	}
}

// 反射图保留实际的接口层，已验证的映射键也遵循相同的递归规则。
func TestBudgetPreservesReflectedInterfaceLayers(t *testing.T) {
	type fields []any
	for _, tc := range []struct {
		value any
		nodes int
	}{
		{nil, 1},
		{fields{3, nil}, 4},
		{struct{ Visible any }{3}, 3},
		{struct{ hidden any }{3}, 3},
		{map[any]int{3: 1}, 3},
	} {
		budget := tc.nodes - 1
		if _, err := CopyAtWithBudget(tc.value, 0, nil, &budget); !errors.Is(err, ErrNodeLimit) {
			t.Fatalf("%T 缺少一个节点应报告预算耗尽: %v", tc.value, err)
		}
		budget = tc.nodes
		out, err := CopyAtWithBudget(tc.value, 0, nil, &budget)
		if err != nil || budget != 0 || !reflect.DeepEqual(out, tc.value) {
			t.Fatalf("%T 的接口层计数或值改变: 剩余 %d, %v", tc.value, budget, err)
		}
	}
}
