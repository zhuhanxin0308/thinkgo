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

func TestBudgetChargesImmutableDescendants(t *testing.T) {
	type leaf struct{ code int }
	value := [2]leaf{{1}, {2}}
	// 同一分支含数组、两个结构和两个整数；每项标量映射键沿用容器成员的基础成本。
	for _, input := range []any{
		struct{ Data [2]leaf }{value}, struct{ data [2]leaf }{value},
		map[int][2]leaf{0: value}, map[[2]leaf]int{value: 0},
	} {
		const nodes = 6
		budget := nodes - 1
		if _, err := CopyAtWithBudget(input, 0, nil, &budget); !errors.Is(err, ErrNodeLimit) {
			t.Errorf("%T 应因超预算拒绝: %v", input, err)
		}
		budget = nodes
		got, err := CopyAtWithBudget(input, 0, nil, &budget)
		if err != nil || budget != 0 || !reflect.DeepEqual(got, input) {
			t.Errorf("%T 恰好达到预算应保持值与类型: 剩余=%d 错误=%v", input, budget, err)
		}
	}
}
