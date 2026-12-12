package db

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
)

// 同一查询可以派生互不影响的兄弟 JOIN，即使源切片有多余容量。
func TestJoinBranchesKeepOnlyTheirOwnClauses(t *testing.T) {
	base := NewDB(&mockConnection{}).Table("orders").Join("customers", "orders.customer_id = customers.id").Where("orders.active", 1)
	base.joins = slices.Grow(base.joins, 4)
	first := base.Join("items", "orders.id = items.order_id")
	second := base.Page(1, 10).LeftJoin("shipments", "orders.id = shipments.order_id")
	third := first.RightJoin("payments", "orders.id = payments.order_id")
	last := base.RightJoin("returns", "orders.id = returns.order_id")
	for _, test := range []struct {
		query   *Query
		clauses string
	}{
		{base, ""},
		{first, " JOIN items ON orders.id = items.order_id"},
		{second, " LEFT JOIN shipments ON orders.id = shipments.order_id"},
		{third, " JOIN items ON orders.id = items.order_id RIGHT JOIN payments ON orders.id = payments.order_id"},
		{last, " RIGHT JOIN returns ON orders.id = returns.order_id"},
	} {
		statement, args, err := test.query.BuildSelectSQL()
		beforeWhere, _, found := strings.Cut(statement, " WHERE ")
		want := "SELECT orders.* FROM orders JOIN customers ON orders.customer_id = customers.id" + test.clauses
		if err != nil || !found || beforeWhere != want || len(args) != 1 || args[0] != 1 {
			t.Errorf("分支 SQL 或绑定改变: got %q %v, want %q, err=%v", statement, args, want, err)
		}
	}
}

// 只计量从已有 JOIN 报表查询派生字段、排序和页码，不含 SQL 执行。
func BenchmarkJoinedQueryPageBranch(b *testing.B) {
	database := NewDB(&SQLConnection{Builder: &builder.Sqlite{}})
	for _, joins := range []int{0, 1, 4, 8} {
		b.Run(fmt.Sprintf("joins%d", joins), func(b *testing.B) {
			base := database.Table("orders")
			for i := range joins {
				table := fmt.Sprintf("detail%d", i)
				base = base.LeftJoin(table, "orders.id = "+table+".order_id")
			}
			var page *Query
			b.ReportAllocs()
			for b.Loop() {
				page = base.Field("orders.id").Order("orders.id DESC").Page(2, 20)
			}
			sql, _, err := page.BuildSelectSQL()
			if err != nil || strings.Count(sql, " JOIN ") != joins || !strings.Contains(sql, "LIMIT 20 OFFSET 20") {
				b.Fatalf("SQL 或页码不符: %q, %v", sql, err)
			}
		})
	}
}
