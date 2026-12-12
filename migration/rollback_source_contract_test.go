package migration

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/db"
)

type independentHistoryStore struct {
	migrationStoreProbe
	other *DatabaseStore
}

func (s *independentHistoryStore) Ensure(ctx context.Context) error {
	_, err := s.other.Applied(ctx)
	return err
}

func (s *independentHistoryStore) Applied(ctx context.Context) ([]History, error) {
	if _, err := s.other.Applied(ctx); err != nil {
		return nil, err
	}
	return s.migrationStoreProbe.Applied(ctx)
}

// 独立存储可以读取旁路数据库，但旁路历史不能成为当前回滚的排序权威。
func TestRollbackKeepsIndependentHistoryAuthority(t *testing.T) {
	session := newStatefulMigrationSQLSession("postgres")
	for _, name := range []string{"other_a", "other_b"} {
		session.history[name] = inMemoryHistoryRow{name: name, checksum: firstChecksum, batch: 1, appliedAt: "unknown"}
	}
	store := &independentHistoryStore{other: &DatabaseStore{database: db.NewDB(nil), dialect: session.dialect, executor: session}}
	registry := NewRegistry()
	names := []string{"202612010001_first", "202612010002_second"}
	for _, name := range names {
		if err := registry.Register(mustMigration(t, name, firstChecksum)); err != nil {
			t.Fatal(err)
		}
		store.applied = append(store.applied, History{Name: name, Checksum: firstChecksum, Batch: 1})
	}
	runner, err := NewRunner(registry, store)
	if err != nil {
		t.Fatal(err)
	}
	result, err := runner.Rollback(t.Context(), 1)
	if err != nil || !slices.Equal(result.Names, []string{names[1], names[0]}) {
		t.Fatalf("独立有序历史被旁路数据阻断：%v，%v", result, err)
	}
}

// 不确定顺序不能遮蔽必须优先处理的 dirty journal。
func TestRollbackRetainsDirtyErrorPriority(t *testing.T) {
	session := newStatefulMigrationSQLSession("postgres")
	for _, table := range []string{migrationHistoryTable, migrationJournalTable, migrationFenceTable} {
		session.tables[table] = true
	}
	registry := NewRegistry()
	for _, name := range []string{"202612010001_first", "202612010002_second"} {
		if err := registry.Register(mustMigration(t, name, firstChecksum)); err != nil {
			t.Fatal(err)
		}
		session.history[name] = inMemoryHistoryRow{name: name, checksum: firstChecksum, batch: 1, appliedAt: "unknown"}
		session.journal[name] = inMemoryJournalRow{
			name: name, checksum: firstChecksum, batch: 1, operation: "apply", state: "failed",
			fencingToken: 1, startedAt: "2026-12-01T00:00:00Z", finishedAt: "2026-12-01T00:00:00Z",
		}
	}
	base := &DatabaseStore{database: db.NewDB(nil), dialect: session.dialect, executor: session, session: session}
	runner, err := NewRunner(registry, &sessionPinnedDatabaseStore{base: base, session: session})
	if err != nil {
		t.Fatal(err)
	}
	if result, err := runner.Rollback(t.Context(), 1); !errors.Is(err, ErrMigrationDirty) || len(result.Names) != 0 {
		t.Fatalf("必须优先返回 dirty 状态：%v，%v", result, err)
	}
}
