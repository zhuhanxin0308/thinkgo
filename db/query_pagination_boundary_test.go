package db

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
)

type paginationReadCounter struct {
	paginateMockConnection
	countCalls  int
	selectCalls int
	countErr    error
}

func (c *paginationReadCounter) Select(ctx context.Context, request SelectRequest) ([]map[string]any, error) {
	c.selectCalls++
	return c.paginateMockConnection.Select(ctx, request)
}

func (c *paginationReadCounter) Count(context.Context, CountRequest) (int64, error) {
	c.countCalls++
	return c.count, c.countErr
}

func TestQueryPaginateValidatesBeforeReading(t *testing.T) {
	maxInt := int(^uint(0) >> 1)
	conn := &paginationReadCounter{countErr: errors.New("计数服务不可用")}
	query := NewDB(conn).Table("orders")
	if result, err := query.Paginate(maxInt, 2); !errors.Is(err, ErrInvalidPagination) || result != nil || conn.countCalls != 0 || conn.selectCalls != 0 {
		t.Fatalf("偏移溢出应先于数据库错误返回：COUNT=%d SELECT=%d err=%v", conn.countCalls, conn.selectCalls, err)
	}
	conn.countErr, conn.count = nil, -1
	if result, err := query.Paginate(1, 2); !errors.Is(err, ErrInvalidPagination) || result != nil || conn.countCalls != 1 || conn.selectCalls != 0 {
		t.Fatalf("非法总数后不应读取列表：COUNT=%d SELECT=%d err=%v", conn.countCalls, conn.selectCalls, err)
	}
	conn.count = 0
	result, err := query.Paginate(0, 0)
	if err != nil || result.Page != 1 || result.PageSize != DefaultPageSize || result.List == nil || conn.countCalls != 2 || conn.selectCalls != 1 {
		t.Fatalf("合法空页应使用默认值并返回非空列表：%#v %v", result, err)
	}
}

func TestGroupedCountKeepsProjectionAlias(t *testing.T) {
	database, raw := newModelScanSQLite(t)
	if _, err := raw.Exec("CREATE TABLE orders (category TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("INSERT INTO orders VALUES ('a'), ('a'), ('b'), ('c')"); err != nil {
		t.Fatal(err)
	}
	for _, alias := range []string{"bucket", "tg_one"} {
		query := database.Table("orders").Field("category AS " + alias).Group(alias).Order(alias)
		for _, tc := range []struct {
			query *Query
			total int64
		}{{query, 3}, {query.Distinct(), 3}, {query.Where("category = ?", "unknown"), 0},
			{query.HavingField("COUNT(*)", ">", 1), 1}, {query.Group("category").HavingField(alias, "!=", "a"), 2}} {
			rows, err := tc.query.Select()
			if err != nil || int64(len(rows)) != tc.total {
				t.Fatalf("分组列表结果错误：%v / %v", rows, err)
			}
			total, err := tc.query.Count()
			if err != nil || total != tc.total {
				t.Fatalf("统计分组别名 %q 期望 %d，实际 %d：%v", alias, tc.total, total, err)
			}
		}
		first, err := query.Paginate(1, 2)
		if err != nil || !first.HasMore || first.Total != 3 || len(first.List) != 2 || first.List[0][alias] != "a" || first.List[1][alias] != "b" {
			t.Fatalf("分组首页错误：%#v / %v", first, err)
		}
		last, err := query.Paginate(2, 2)
		if err != nil || last.HasMore || last.LastPage != 2 || len(last.List) != 1 || last.List[0][alias] != "c" {
			t.Fatalf("分组末页错误：%#v / %v", last, err)
		}
	}
	err := database.Transaction(func(tx *Tx) error {
		total, err := tx.Table("orders").Field("category AS bucket").Group("bucket").Count()
		if total != 3 && err == nil {
			t.Fatalf("事务内分组数错误：%d", total)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestGroupedCountPreservesOnlyGroupProjectionOnJoin(t *testing.T) {
	for _, dialect := range []Builder{&builder.Pgsql{}, &builder.Mysql{}} {
		var statement string
		database := newCursorProjectionTestDB(t, dialect, func(query string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
			statement = query
			return []string{"tg_count"}, [][]driver.Value{{int64(2)}}, nil
		})
		query := database.Table("orders").Join("users", "orders.user_id = users.id").
			Field("orders.id, users.id, users.category AS bucket, users.name AS unused").Group("bucket")
		count, err := query.Count()
		if err != nil || count != 2 || !strings.Contains(statement, "bucket") || strings.Contains(statement, "unused") ||
			!strings.Contains(statement, dialect.QuoteFields("users.category AS bucket")) {
			t.Fatalf("派生表应只保留分组引用的别名：%s / %v", statement, err)
		}
	}
}

func TestGroupedCountUsesOnlyHavingIdentifiers(t *testing.T) {
	for _, tc := range []struct {
		dialect Builder
		having  string
	}{
		{&builder.Mysql{}, "`picked` <> ? AND 'unused' <> ? /* unused */"},
		{&builder.Mysql{}, "\"picked\" <> ? AND 'unused' <> ? /* unused */"},
		{&builder.Sqlite{}, "[picked] <> ? AND 'unused' <> ? /* unused */"},
		{&builder.Sqlite{}, "\"picked\" <> ? AND 'unused' <> ? /* unused */"},
	} {
		var statement string
		database := newCursorProjectionTestDB(t, tc.dialect, func(query string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
			statement = query
			return []string{"tg_count"}, [][]driver.Value{{int64(2)}}, nil
		})
		query := database.Table("orders").Field("category AS picked, amount AS unused").Group("category").
			HavingRaw(tc.having, "unused", "anything")
		if _, err := query.Count(); err != nil {
			t.Fatal(err)
		}
		preserved := strings.Contains(statement, tc.dialect.QuoteFields("amount AS unused"))
		if !strings.Contains(statement, tc.dialect.QuoteFields("category AS picked")) || preserved != (tc.dialect.DialectName() == "sqlite") {
			t.Fatalf("原生过滤未保留方言所需的投影：%s", statement)
		}
	}
}
