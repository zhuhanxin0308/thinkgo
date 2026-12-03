package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
)

type observedScanDialect struct {
	builder.Sqlite
	open atomic.Int32
	late atomic.Int32
}

func (b *observedScanDialect) DialectName() string {
	if b.open.Load() != 0 {
		b.late.Add(1)
	}
	return b.Sqlite.DialectName()
}

type scanOrderDriver struct{ b *observedScanDialect }

func (d scanOrderDriver) Open(string) (driver.Conn, error) {
	return &scanOrderConn{hardeningSQLDriverConnection: hardeningSQLDriverConnection{recorder: &hardeningSQLRecorder{}}, b: d.b}, nil
}

type scanOrderConn struct {
	hardeningSQLDriverConnection
	b *observedScanDialect
}

func (c *scanOrderConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.hardeningSQLDriverConnection.QueryContext(ctx, q, args)
	if err != nil {
		return nil, err
	}
	c.b.open.Add(1)
	return &scanOrderRows{Rows: rows, b: c.b}, nil
}

type scanOrderRows struct {
	driver.Rows
	b *observedScanDialect
}

func (r *scanOrderRows) Close() error { defer r.b.open.Add(-1); return r.Rows.Close() }

// 只验证正常操作的先后顺序，避免让任何可扩展方言回调获得尚未交接的 Rows。
func TestScanDialectChosenBeforeRowsOpen(t *testing.T) {
	dialect := new(observedScanDialect)
	name := fmt.Sprintf("scan_order_%d", hardeningSQLDriverSequence.Add(1))
	sql.Register(name, scanOrderDriver{dialect})
	h, err := sql.Open(name, "")
	if err != nil {
		t.Fatal(err)
	}
	h.SetMaxOpenConns(1)
	conn := &SQLConnection{DB: h, Builder: dialect}
	database := NewDB(conn)
	t.Cleanup(func() { _ = database.Close() })
	stop := func(map[string]any) bool { return false }
	ctx := t.Context()
	for _, tc := range []struct {
		name string
		run  func() error
	}{
		{"raw", func() error { _, e := conn.QueryContext(ctx, "SELECT 1"); return e }},
		{"stream", func() error { return conn.QueryEachContext(ctx, "SELECT 1", stop) }},
		{"select", func() error { _, e := database.Table("items").Select(); return e }},
		{"each", func() error { return database.Table("items").Each(stop) }},
		{"column", func() error { _, e := database.Table("items").Column("value"); return e }},
		{"tx", func() error {
			return database.TransactionContext(ctx, func(tx *Tx) error { _, e := tx.QueryContext(ctx, "SELECT 1"); return e })
		}},
		{"tx-select", func() error {
			return database.TransactionContext(ctx, func(tx *Tx) error { _, e := tx.Table("items").Select(); return e })
		}},
		{"tx-each", func() error {
			return database.TransactionContext(ctx, func(tx *Tx) error { return tx.Table("items").Each(stop) })
		}},
		{"pinned", func() error {
			return database.WithPinnedSQLConnection(ctx, func(c PinnedSQLConnection) error { _, e := c.QueryContext(ctx, "SELECT 1"); return e })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.run(); err != nil {
				t.Fatal(err)
			}
			if dialect.open.Load() != 0 || dialect.late.Swap(0) != 0 || h.Stats().InUse != 0 {
				t.Fatal("Rows 未归还或打开之后才读取了方言")
			}
		})
	}
}
