package db

import (
	"errors"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
)

type rawBudgetProbe struct {
	builder.Sqlite
	checks int
	change func()
}

func (p *rawBudgetProbe) MaxBindParams() int {
	p.checks++
	if p.change != nil {
		p.change()
		return 2
	}
	return 1
}

func TestNativeRawEntryValidatesBindingBudgetOnce(t *testing.T) {
	conn, _ := newStatementCacheConnection(t)
	probe := new(rawBudgetProbe)
	conn.Builder = probe
	database := NewDB(conn)
	for _, endpoint := range []ContextualRawQueryable{database, conn} {
		before := probe.checks
		if _, err := endpoint.QueryContext(t.Context(), "SELECT ?", 1); err != nil {
			t.Fatal(err)
		}
		if _, err := endpoint.ExecuteContext(t.Context(), "UPDATE items SET n = ?", 2); err != nil {
			t.Fatal(err)
		}
		if got := probe.checks - before; got != 2 {
			t.Errorf("%T 的两次操作校验预算 %d 次，期望各一次", endpoint, got)
		}
		if _, err := endpoint.QueryContext(t.Context(), "SELECT ?, ?", 1, 2); !errors.Is(err, ErrQueryArgumentsTooMany) {
			t.Fatalf("%T 未拒绝超过预算的语句: %v", endpoint, err)
		}
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecuteContext(t.Context(), "UPDATE items SET n = ?"); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("关闭后的非法 SQL 应保留参数校验错误: %v", err)
	}
	if _, err := database.QueryContext(t.Context(), "SELECT 1"); !errors.Is(err, ErrDatabaseClosed) {
		t.Fatalf("关闭后的合法 SQL 应报告连接关闭: %v", err)
	}
}

func TestNativeRawCallUsesCurrentConnectionBudget(t *testing.T) {
	for _, replaceHandle := range []bool{false, true} {
		conn, _ := newStatementCacheConnection(t)
		database := NewDB(conn)
		replacement := new(rawBudgetProbe)
		conn.Builder = &rawBudgetProbe{change: func() {
			if replaceHandle {
				next, _ := newStatementCacheConnection(t)
				next.Builder = replacement
				if err := database.attachManagedConnection(newManagedConnection(next)); err != nil {
					t.Fatal(err)
				}
			} else {
				conn.Builder = replacement
			}
		}}
		if _, err := database.QueryContext(t.Context(), "SELECT ?, ?", 1, 2); !errors.Is(err, ErrQueryArgumentsTooMany) {
			t.Errorf("预检后替换连接或构建器必须使用新预算: replaceHandle=%t err=%v", replaceHandle, err)
		}
	}
}

func BenchmarkNativeRawValidation(b *testing.B) {
	conn, _ := newStatementCacheConnection(b)
	conn.Builder = &builder.Mysql{}
	database := NewDB(conn)
	const parameters = 8192
	statement := "SELECT id FROM items WHERE id IN (" + strings.Repeat("?,", parameters-1) + "?)"
	args := make([]interface{}, parameters)
	for i := range args {
		args[i] = int64(i)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := database.QueryContext(b.Context(), statement, args...); err != nil {
			b.Fatal(err)
		}
	}
}
