package db

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
)

func TestSQLScanDistinguishesNullAndEmptyBinary(t *testing.T) {
	database, raw := newModelScanSQLite(t)
	const source = "SELECT 1 AS id, NULL AS payload UNION ALL SELECT 2, X'' UNION ALL SELECT 3, X'0102'"
	if _, err := raw.Exec("CREATE VIEW binary_states AS " + source); err != nil {
		t.Fatal(err)
	}
	query := database.Table("binary_states").Order("id ASC")
	check := func(value any, want string, err error) {
		t.Helper()
		data, encodeErr := json.Marshal(value)
		if err != nil || encodeErr != nil || string(data) != want {
			t.Errorf("二进制结果 %s，期望 %s，错误=%v/%v", data, want, err, encodeErr)
		}
	}
	const list = `[null,"","AQI="]`
	const rows = `[{"id":1,"payload":null},{"id":2,"payload":""},{"id":3,"payload":"AQI="}]`
	selected, err := query.Select()
	check(selected, rows, err)
	values, err := query.Column("payload")
	check(values, list, err)
	indexed, err := query.Column("payload", "id")
	check(indexed, `{"1":null,"2":"","3":"AQI="}`, err)
	empty, err := query.Where("id = ?", 2).Value("payload")
	check(empty, `""`, err)
	var streamed []any
	err = query.Each(func(row map[string]any) bool {
		streamed = append(streamed, row["payload"])
		return true
	})
	check(streamed, list, err)
	const selectSQL = "SELECT id, payload FROM binary_states ORDER BY id"
	queried, err := database.Query(selectSQL)
	check(queried, rows, err)
	err = database.WithPinnedSQLConnection(t.Context(), func(session PinnedSQLConnection) error {
		queried, err := session.QueryContext(t.Context(), selectSQL)
		check(queried, rows, err)
		return session.TransactionContext(t.Context(), func(tx ContextualRawQueryable) error {
			queried, err := tx.QueryContext(t.Context(), selectSQL)
			check(queried, rows, err)
			return err
		})
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSingleRowCacheUsesPreparedCountAndReturning(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		connection, state := newStatementCacheConnection(t)
		connection.Builder = &builder.Pgsql{}
		if !enabled {
			connection.statementCapacity = 0
		}
		q := NewDB(connection).Table("orders")
		for i := range 3 {
			if value, err := q.Where("id = ?", i).Count(); err != nil || value != 1 {
				t.Fatalf("Count 错误：%d，%v", value, err)
			}
			if id, err := q.InsertGetId(map[string]any{"customer": i}); err != nil || id != int64(1) {
				t.Fatalf("RETURNING 错误：%v，%v", id, err)
			}
		}
		want := int64(6)
		if enabled {
			want = 2
		}
		if got := state.prepares.Load(); got != want {
			t.Fatalf("缓存=%v，预编译 %d 次，期望 %d", enabled, got, want)
		}
	}
}

func TestSingleRowSurvivesCacheEvictionUntilScan(t *testing.T) {
	connection, state := newConcurrentStatementCacheConnection(t)
	connection.statementCapacity = 1
	row, err := connection.queryRowContext(t.Context(), "SELECT value FROM orders")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Query("SELECT value FROM customers"); err != nil {
		t.Fatal(err)
	}
	if state.closes.Load() != 0 {
		t.Fatal("淘汰过早关闭了仍有待扫描行的底层语句")
	}
	var value int
	if err := row.Scan(&value); err != nil || value != 1 || state.closes.Load() != 1 {
		t.Fatalf("单行扫描与语句回收错误：%d, %v, 关闭=%d", value, err, state.closes.Load())
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := NewDB(connection).Table("orders").WithContext(cancelled).Count(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Count 未返回取消原因：%v", err)
	}
	if err := connection.Close(); err != nil || state.closes.Load() != 2 {
		t.Fatalf("关闭未释放其余语句：%v，关闭=%d", err, state.closes.Load())
	}
	if _, err := NewDB(connection).Table("orders").Count(); !errors.Is(err, ErrDatabaseClosed) {
		t.Fatalf("关闭后仍能获取单行查询租约：%v", err)
	}
}

type borrowedPageConnection struct {
	mockConnection
	rows []map[string]any
}

func (c *borrowedPageConnection) Select(context.Context, SelectRequest) ([]map[string]any, error) {
	return c.rows, nil
}

func TestPageDoesNotRetainOrMutateBorrowedProbe(t *testing.T) {
	source := &borrowedPageConnection{rows: []map[string]any{{"id": 1}, {"id": 2}}}
	page, err := NewDB(source).Table("orders").SeekPage(1, "id", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !page.HasMore || page.NextCursor != 1 || len(page.List) != 1 || cap(page.List) != 1 ||
		&page.List[0] == &source.rows[0] || source.rows[1]["id"] != 2 {
		t.Fatalf("自定义驱动结果的探测行或所有权错误：%+v", page)
	}
}

func TestSQLChunksExposeOnlyVisibleRows(t *testing.T) {
	database, raw := newModelScanSQLite(t)
	if _, err := raw.Exec("CREATE VIEW chunk_items AS SELECT 1 AS id UNION ALL SELECT 2"); err != nil {
		t.Fatal(err)
	}
	q := database.Table("chunk_items").Order("id ASC")
	check := func(rows []map[string]any) bool {
		if len(rows) != 1 || cap(rows) != 1 || rows[0]["id"] != int64(1) {
			t.Errorf("交付的分页包含探测槽位：len=%d cap=%d 行=%v", len(rows), cap(rows), rows)
		}
		return false
	}
	if err := q.Chunk(1, check); err != nil {
		t.Fatal(err)
	}
	if err := q.ChunkById(1, "id", check); err != nil {
		t.Fatal(err)
	}
	page, err := q.SeekPage(1, "id", nil)
	if err != nil || page.NextCursor != int64(1) || !page.HasMore {
		t.Fatalf("游标错误：%v, %v", page, err)
	}
	check(page.List)
}
