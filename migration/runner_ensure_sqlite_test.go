//go:build cgo

package migration

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
)

type migrationTableCheckConnector struct {
	migrationSQLiteFaultConnector
	tables []string
}

func (s *migrationTableCheckConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := s.migrationSQLiteFaultConnector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &migrationTableCheckConn{conn.(*sqlite3.SQLiteConn), s}, nil
}

type migrationTableCheckConn struct {
	*sqlite3.SQLiteConn
	store *migrationTableCheckConnector
}

func (c *migrationTableCheckConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "sqlite_master") && len(args) == 1 {
		c.store.tables = append(c.store.tables, args[0].Value.(string))
	}
	return c.SQLiteConn.QueryContext(ctx, query, args)
}

// 透过真实驱动记录初始化查询。独立操作均重新核验三表，旧库兼容的 Journal 查询另外核验自身。
func TestDatabaseRunnerChecksPreparedTablesOncePerOperation(t *testing.T) {
	probe := &migrationTableCheckConnector{migrationSQLiteFaultConnector: migrationSQLiteFaultConnector{
		backend: &sqlite3.SQLiteDriver{}, path: filepath.Join(t.TempDir(), "check.sqlite"),
	}}
	handle := sql.OpenDB(probe)
	handle.SetMaxOpenConns(1)
	database := db.NewDB(db.NewSQLConnection(handle, &builder.Sqlite{}))
	t.Cleanup(func() { _ = database.Close() })
	store, err := NewDatabaseStore(database)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	runner, err := NewRunner(NewRegistry(), store)
	if err != nil {
		t.Fatal(err)
	}
	for _, operation := range []func() error{
		func() error { _, err := runner.Apply(t.Context()); return err },
		func() error { _, err := runner.Status(t.Context()); return err },
		func() error { _, err := runner.Rollback(t.Context(), 1); return err },
	} {
		before := len(probe.tables)
		if err := operation(); err != nil {
			t.Fatal(err)
		}
		if checked := probe.tables[before:]; !slices.Equal(checked, []string{migrationHistoryTable, migrationJournalTable, migrationFenceTable, migrationJournalTable}) {
			t.Fatalf("持锁操作应只初始检查一次三张元表，另保留 Journal 自检：%v", checked)
		}
	}
	// 一次真实失败生成 durable journal。恢复改变历史后仍须再执行完整的三表核验。
	failed, err := NewSQL("202608150001_failed", []string{"INSERT INTO missing_recovery_table VALUES (1)"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	registry := NewRegistry()
	if err := registry.Register(failed); err != nil {
		t.Fatal(err)
	}
	recovery, err := NewRunner(registry, store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := recovery.Apply(t.Context()); err == nil {
		t.Fatal("预期生成可恢复的失败记录")
	}
	before := len(probe.tables)
	if err := recovery.ResolveDirty(t.Context(), failed.Name(), RecoveryMarkReverted); err != nil {
		t.Fatal(err)
	}
	onePass := []string{migrationHistoryTable, migrationJournalTable, migrationFenceTable, migrationJournalTable}
	if checked := probe.tables[before:]; !slices.Equal(checked, slices.Concat(onePass, onePass)) {
		t.Fatalf("恢复前后应分别核验真实元表：%v", checked)
	}
}

type migrationHistoryReplacingStore struct{ *DatabaseStore }

func (s migrationHistoryReplacingStore) WithMigrationLock(ctx context.Context, next func(Store) error) error {
	return s.DatabaseStore.WithMigrationLock(ctx, func(bound Store) error {
		// 自定义存储在交接前执行了 DDL，不能复用准备阶段的三表判断。
		if _, err := bound.(*DatabaseStore).activeExecutor().ExecuteContext(ctx, "DROP TABLE "+migrationHistoryTable); err != nil {
			return err
		}
		return next(bound)
	})
}

func TestRunnerChecksStoreAfterCustomLockPreparation(t *testing.T) {
	store, err := NewDatabaseStore(newSQLiteMigrationDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	runner, err := NewRunner(NewRegistry(), migrationHistoryReplacingStore{store})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Status(t.Context()); err != nil {
		t.Fatalf("自定义锁已替换元表，Runner 应在交接后重新核验：%v", err)
	}
	if _, initialized, err := store.Inspect(t.Context()); err != nil || !initialized {
		t.Fatalf("本次操作没有恢复元表：%v，%v", initialized, err)
	}
}
