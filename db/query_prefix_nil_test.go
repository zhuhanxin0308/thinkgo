package db

import (
	"errors"
	"testing"
)

func TestInvalidWhereOnNilQueryReturnsTerminalError(t *testing.T) {
	cyclic := make(map[string]any)
	cyclic["self"] = cyclic
	for _, test := range []struct {
		name  string
		chain func(*Query) *Query
	}{
		{"无效批量三元组", func(q *Query) *Query { return q.WhereFields([][]any{{"id"}}) }},
		{"单个条件的值不能快照", func(q *Query) *Query { return q.WhereField("id", "=", cyclic) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			var q *Query
			if _, _, err := test.chain(q).BuildSelectSQL(); !errors.Is(err, ErrInvalidQuery) {
				t.Fatalf("空查询链应由执行端返回查询错误: %v", err)
			}
		})
	}
}
