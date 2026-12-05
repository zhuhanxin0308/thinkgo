package db

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
)

// Counting the ordinary public Builder call on a real SQLite query avoids
// depending on noisy timing and includes the entire Model.Select call path.
type countingScanSqlite struct {
	builder.Sqlite
	calls int
}

func (b *countingScanSqlite) DialectName() string { b.calls++; return b.Sqlite.DialectName() }

func TestModelSelectDialectCostIndependentOfRows(t *testing.T) {
	sqlDB, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	dialect := &countingScanSqlite{}
	database := NewDB(NewSQLConnection(sqlDB, dialect))
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := sqlDB.Ping(); err != nil {
		if strings.Contains(err.Error(), "CGO_ENABLED=0") || strings.Contains(err.Error(), "requires cgo") {
			t.Skip(err)
		}
		t.Fatal(err)
	}
	if _, err := sqlDB.Exec(`CREATE TABLE receipts (id INTEGER PRIMARY KEY); INSERT INTO receipts(id) VALUES(1),(2),(3),(4),(5),(6),(7),(8);`); err != nil {
		t.Fatal(err)
	}
	type dto struct{ ID int64 }
	type active struct {
		*Model
		ID int64
	}
	model := NewModel(database, "receipts")
	for _, records := range []bool{false, true} {
		n := 0
		for _, size := range []int{1, 8} {
			q := model.Query().Order("id").Limit(size)
			dialect.calls = 0
			if records {
				var rows []*active
				if err := q.Select(&rows); err != nil || len(rows) != size || rows[size-1].ID != int64(size) || rows[size-1].Model == nil || rows[size-1].record.identity != int64(size) {
					t.Fatalf("records=%v, size=%d, row validation failed: %v", records, size, err)
				}
			} else {
				var rows []dto
				if err := q.Select(&rows); err != nil || len(rows) != size || rows[size-1].ID != int64(size) {
					t.Fatalf("records=%v, size=%d, row validation failed: %v", records, size, err)
				}
			}
			t.Logf("records=%v rows=%d calls=%d", records, size, dialect.calls)
			if size == 1 {
				n = dialect.calls
				if n == 0 {
					t.Fatal("dialect observer was not used")
				}
			} else if dialect.calls != n {
				t.Errorf("records=%v: dialect calls grew with result rows: %d -> %d", records, n, dialect.calls)
			}
		}
	}
}
