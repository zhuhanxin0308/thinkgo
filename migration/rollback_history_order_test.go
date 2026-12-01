package migration

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/db"
)

// 无持久插入次序的数据库不能按名称猜测旧批次顺序，独立新批次及只读诊断应照常可用。
func TestRollbackRejectsUnorderedDatabaseBatchBeforeAnyDown(t *testing.T) {
	const first = "202612010001_first"
	const second = "202612010002_second"
	const latest = "202612010003_latest"
	const validTime = "2026-12-01T00:00:00Z"
	session := newStatefulMigrationSQLSession("postgres")
	session.tables[migrationHistoryTable] = true
	session.tables[migrationJournalTable] = true
	session.tables[migrationFenceTable] = true
	registry := NewRegistry()
	for _, name := range []string{first, second, latest} {
		if err := registry.Register(mustMigration(t, name, firstChecksum)); err != nil {
			t.Fatal(err)
		}
		batch := int64(1)
		if name == latest {
			batch++
		}
		var at any = validTime
		if name == second || name == latest {
			// lib/pq 默认以原始字节交付 PostgreSQL 的无穷时间。
			at = []byte("infinity")
		}
		session.history[name] = inMemoryHistoryRow{name: name, checksum: firstChecksum, batch: batch, appliedAt: at}
		session.journal[name] = inMemoryJournalRow{
			name: name, checksum: firstChecksum, batch: batch, operation: "apply", state: "applied",
			fencingToken: 1, startedAt: validTime, finishedAt: validTime,
		}
	}
	base := &DatabaseStore{database: db.NewDB(nil), dialect: session.dialect, executor: session, session: session}
	runner, err := NewRunner(registry, &sessionPinnedDatabaseStore{base: base, session: session})
	if err != nil {
		t.Fatal(err)
	}
	if statuses, err := runner.Status(t.Context()); err != nil || len(statuses) != len(session.history) {
		t.Fatalf("状态读取不应依赖批内执行次序：%v，%v", statuses, err)
	}
	if statuses, initialized, err := runner.InspectStatus(t.Context()); err != nil || !initialized || len(statuses) != len(session.history) {
		t.Fatalf("只读诊断失败：%v，%t，%v", statuses, initialized, err)
	}
	result, err := runner.Rollback(t.Context(), 2)
	if !errors.Is(err, ErrMigrationDrift) || len(result.Names) != 0 || len(session.history) != 3 {
		t.Fatalf("无法证明选中旧批次的次序时不能先回滚新批次：%+v，错误 %v，历史 %v", result, err, session.history)
	}
	result, err = runner.Rollback(t.Context(), 1)
	if err != nil || !slices.Equal(result.Names, []string{latest}) || len(session.history) != 2 {
		t.Fatalf("只有一项的新批次应能独立回滚：%+v，错误 %v，历史 %v", result, err, session.history)
	}
}

// MySQL 的零日期可被驱动返回为 Go 零时间；它不是该方言 TIMESTAMP 的合法时刻。
func TestRollbackRejectsMySQLDriverZeroDate(t *testing.T) {
	session := newStatefulMigrationSQLSession("mysql")
	session.tables[migrationHistoryTable] = true
	session.tables[migrationJournalTable] = true
	session.tables[migrationFenceTable] = true
	registry := NewRegistry()
	for _, name := range []string{firstRecoveryName, secondRecoveryName} {
		if err := registry.Register(mustMigration(t, name, firstChecksum)); err != nil {
			t.Fatal(err)
		}
		session.history[name] = inMemoryHistoryRow{name: name, checksum: firstChecksum, batch: 1, appliedAt: time.Time{}}
	}
	base := &DatabaseStore{database: db.NewDB(nil), dialect: session.dialect, executor: session}
	runner, err := NewRunner(registry, struct{ Store }{base})
	if err != nil {
		t.Fatal(err)
	}
	result, err := runner.Rollback(t.Context(), 1)
	if !errors.Is(err, ErrMigrationDrift) || len(result.Names) != 0 || len(session.history) != 2 {
		t.Fatalf("旧库的零日期无法证明回滚次序：%v，%v，历史 %v", result, err, session.history)
	}
}
