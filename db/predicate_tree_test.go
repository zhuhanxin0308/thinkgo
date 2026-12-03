package db

import (
	"errors"
	"reflect"
	"testing"
)

// TestPredicateTreePreservesBooleanAndOwnership 验证条件树保留布尔边界，外部快照不能修改查询值。
func TestPredicateTreePreservesBooleanAndOwnership(t *testing.T) {
	database := NewDB(&queryHardeningConnection{})
	query := database.Table("users").Where("tenant", 7).Where(func(group *ConditionGroup) {
		group.Where("age", ">=", 18).WhereOr("role", "admin")
	}).WhereIn("id", []interface{}{1, 2}).WhereNull("deleted_at")
	predicate, err := query.operationPredicate()
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := predicate.Nodes()
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 4 || nodes[0].Field != "tenant" || nodes[1].Operator != "OR" || nodes[2].Operator != "IN" || nodes[3].Operator != "IS NULL" {
		t.Fatalf("条件树结构错误: %#v", nodes)
	}
	if nodes[1].Children[0].Operator != ">=" || nodes[1].Children[1].Field != "role" {
		t.Fatalf("分支丢失: %#v", nodes[1])
	}
	nodes[1].Children[0].Values[0] = 99
	nodes[2].Values[0] = 99
	again, err := predicate.Nodes()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(again[2].Values, []interface{}{1, 2}) || again[1].Children[0].Values[0] != 18 {
		t.Fatalf("树快照可变: %#v", again)
	}
	raw, err := database.Table("users").WhereRaw("id = ?", 1).operationPredicate()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.PortableNodes(); !errors.Is(err, ErrUnsafeExpression) {
		t.Fatalf("Raw 来源边界丢失: %v", err)
	}
}

func TestRequestPredicateHandlesOwnTheirMutableSnapshots(t *testing.T) {
	build := func(p Predicate) map[string]func() Predicate {
		return map[string]func() Predicate{
			"select": NewSelectRequest("docs", "", p, "id", "", 0, 0, nil).Predicate,
			"update": NewUpdateRequest("docs", map[string]any{"ok": true}, p, "id").Predicate,
			"delete": NewDeleteRequest("docs", p, "id", false).Predicate,
			"count":  NewCountRequest("docs", p, "id").Predicate,
		}
	}
	input := []byte{42}
	p, err := ParsePredicate([]string{"payload = ?"}, []any{input})
	if err != nil {
		t.Fatal(err)
	}
	requests := build(p)
	input[0] = 99
	p.nodes[0].Values[0].([]byte)[0] = 88 // 构造后原条件的内部存储也不属于请求。
	for name, get := range requests {
		t.Run(name, func(t *testing.T) {
			for range 4 {
				t.Run("consumer", func(t *testing.T) {
					t.Parallel()
					for _, snapshot := range []func() ([]PredicateNode, error){get().Nodes, get().PortableNodes} {
						nodes, err := snapshot()
						if err != nil || len(nodes) != 1 || nodes[0].Values[0].([]byte)[0] != 42 {
							t.Fatalf("条件节点被调用方修改：%v / %v", nodes, err)
						}
						nodes[0].Values[0].([]byte)[0]++
					}
					clause := get().Clauses()[0]
					if clause.Args[0].([]byte)[0] != 42 {
						t.Fatal("SQL 条件值被调用方修改")
					}
					clause.Args[0].([]byte)[0]++
				})
			}
		})
	}
	for name, get := range build(Predicate{err: ErrInvalidQuery}) {
		if _, err := get().Nodes(); !errors.Is(err, ErrInvalidQuery) || get().Empty() {
			t.Errorf("%s 丢失构造错误: %v", name, err)
		}
	}
	for name, get := range build(newPredicate().appendRaw("id = ?", []any{1})) {
		if _, err := get().PortableNodes(); !errors.Is(err, ErrUnsafeExpression) {
			t.Errorf("%s 丢失 Raw 来源: %v", name, err)
		}
	}
}
