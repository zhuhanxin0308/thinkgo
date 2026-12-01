//go:build cgo

package migration

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
)

type recoveryRollbackSQLiteStore struct{ *DatabaseStore }

func (s recoveryRollbackSQLiteStore) WithMigrationLock(ctx context.Context, callback func(Store) error) error {
	return s.DatabaseStore.WithMigrationLock(ctx, func(bound Store) error {
		err := callback(bound)
		if err != nil {
			// 独立保存点的回滚被数据库拒绝，现有迁移锁必须真实回滚整个外层事务。
			savepointErr := bound.(*DatabaseStore).runSQLiteSavepoint(ctx, func(Executor) error { return err })
			return errors.Join(err, savepointErr)
		}
		return nil
	})
}

func TestRecoveryReportsSQLiteTargetAndOuterCommit(t *testing.T) {
	for _, resolution := range []RecoveryResolution{RecoveryMarkApplied, RecoveryMarkReverted} {
		for _, fault := range []string{"other_dirty", "commit", "rollback", "restore", "postread"} {
			t.Run(string(resolution)+"/"+fault, func(t *testing.T) {
				var armed, updated, released atomic.Bool
				database := newSQLiteMigrationAuthorizerDB(t, func(op int, action, arg string) bool {
					if !armed.Load() {
						return false
					}
					if op == sqlite3.SQLITE_UPDATE && action == migrationJournalTable && arg == "state" {
						updated.Store(true)
					}
					if updated.Load() && op == sqlite3.SQLITE_SAVEPOINT && action == "RELEASE" {
						released.Store(true)
					}
					return fault == "commit" && op == sqlite3.SQLITE_TRANSACTION && action == "COMMIT" ||
						fault == "rollback" && op == sqlite3.SQLITE_SAVEPOINT && action == "ROLLBACK" ||
						fault == "restore" && op == sqlite3.SQLITE_PRAGMA && action == "busy_timeout" && arg != "" && arg != "0" ||
						fault == "postread" && released.Load() && op == sqlite3.SQLITE_READ && action == migrationHistoryTable
				})
				store, err := NewDatabaseStore(database)
				if err != nil {
					t.Fatal(err)
				}
				ctx := t.Context()
				if err := store.Ensure(ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := database.ExecuteContext(ctx, "INSERT INTO "+migrationFenceTable+" (lock_name, fencing_token) VALUES (?, ?)", migrationFenceLockName, 1); err != nil {
					t.Fatal(err)
				}
				names := []string{firstRecoveryName}
				if fault == "other_dirty" || fault == "rollback" {
					names = append(names, secondRecoveryName)
				}
				for _, name := range names {
					if _, err := database.ExecuteContext(ctx,
						"INSERT INTO "+migrationJournalTable+" (name, checksum, batch, operation, state, fencing_token, started_at, finished_at, failure_code) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)",
						name, firstChecksum, 1, string(JournalOperationApply), string(JournalFailed), 1, time.Now().UTC(), time.Now().UTC(), migrationFailureOperation); err != nil {
						t.Fatal(err)
					}
				}
				var runnerStore Store = store
				if fault == "rollback" {
					runnerStore = recoveryRollbackSQLiteStore{store}
				}
				runner, err := NewRunner(recoveryRegistry(t), runnerStore)
				if err != nil {
					t.Fatal(err)
				}
				armed.Store(true)
				err = runner.ResolveDirty(ctx, firstRecoveryName, resolution)
				armed.Store(false)
				if fault == "other_dirty" {
					if !errors.Is(err, ErrMigrationDirty) {
						t.Errorf("未保留第二条 dirty 记录的阻断错误: %v", err)
					}
				} else {
					var sqliteErr sqlite3.Error
					if !errors.As(err, &sqliteErr) || sqliteErr.Code != sqlite3.ErrAuth {
						t.Errorf("原生 SQLite 拒绝原因丢失: %v", err)
					}
				}
				confirmed := fault != "commit" && fault != "rollback"
				assertRecoveryStage(t, err, resolution, confirmed)
				if errors.Is(err, ErrMigrationOutcomeUnknown) != (fault == "commit") {
					t.Errorf("实际事务结局与返回错误不符: %v", err)
				}
				history, err := store.Applied(ctx)
				if err != nil || (len(history) == 1) != (confirmed && resolution == RecoveryMarkApplied) {
					t.Fatalf("历史和报告的恢复结果不符: %v, %v", history, err)
				}
				journal, err := store.Journal(ctx)
				wantState := JournalFailed
				if confirmed {
					if resolution == RecoveryMarkApplied {
						wantState = JournalApplied
					} else {
						wantState = JournalReverted
					}
				}
				if err != nil || len(journal) != len(names) || journal[0].State != wantState {
					t.Fatalf("journal 和报告的恢复结果不符: %v, %v", journal, err)
				}
				if fault == "other_dirty" {
					if journal[1].State != JournalFailed {
						t.Fatalf("第二个目标被意外恢复: %v", journal)
					}
					retry := runner.ResolveDirty(ctx, firstRecoveryName, resolution)
					var stage *RecoveryError
					if !errors.Is(retry, ErrMigrationNotDirty) || errors.As(retry, &stage) {
						t.Fatalf("重复恢复的前置检查不应报告本次已执行: %v", retry)
					}
					if err := runner.ResolveDirty(ctx, secondRecoveryName, resolution); err != nil {
						t.Fatalf("第二条记录应可独立恢复: %v", err)
					}
				}
			})
		}
	}
}
