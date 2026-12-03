//go:build cgo

package db

import (
	"reflect"
	"testing"
)

// 真实 SQLite 执行重绘的 SQL：连续 OR 只扩展最后一个分组，不得吞掉租户过滤或污染原分支。
func TestSQLiteWhereOrRedrawKeepsNestedBoundaries(t *testing.T) {
	database, _ := newSQLiteQuoteDatabase(t)
	if _, err := database.Execute("CREATE TABLE offers (id INTEGER PRIMARY KEY, tenant INTEGER, zone TEXT, price INTEGER, status TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Execute("INSERT INTO offers VALUES (1,7,'east',20,'ordinary'),(2,7,'east',80,'featured'),(3,7,'west',80,'ordinary'),(4,8,'west',80,'ordinary'),(5,7,'west',80,'featured')"); err != nil {
		t.Fatal(err)
	}
	base := database.Table("offers").Field("id").Order("id ASC").Where("tenant", 7).Where(func(group *ConditionGroup) {
		group.Where("zone", "east").Where("price", "<=", 50).WhereOr("status", "featured")
	})
	first := base.WhereOr("id", 3)
	second := first.WhereOr("id", 4)
	for _, test := range []struct {
		label string
		query *Query
		want  []int64
	}{
		{"second", second, []int64{1, 2, 3}},
		{"first", first, []int64{1, 2, 3}},
		{"base", base, []int64{1, 2}},
		{"other-branch", base.Where("id", 1), []int64{1}},
	} {
		t.Run(test.label, func(t *testing.T) {
			stmt, args, err := test.query.BuildSelectSQL()
			if err != nil {
				t.Fatal(err)
			}
			rows, err := database.Query(stmt, args...)
			if err != nil {
				t.Fatal(err)
			}
			var ids []int64
			for _, row := range rows {
				id, ok := row["id"].(int64)
				if !ok {
					t.Fatalf("unexpected id: %#v", row["id"])
				}
				ids = append(ids, id)
			}
			if !reflect.DeepEqual(ids, test.want) {
				t.Fatalf("nested OR selected %v, want %v", ids, test.want)
			}
		})
	}
}
