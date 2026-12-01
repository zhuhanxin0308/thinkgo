//go:build cgo

package migration

import (
	"context"
	"errors"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/zhuhanxin0308/thinkgo/v3/db"
)

type recoveryTargetLock struct {
	Store
	lock func(context.Context, func(Store) error) error
}

func (s recoveryTargetLock) WithMigrationLock(ctx context.Context, callback func(Store) error) error {
	return s.lock(ctx, callback)
}

func newDirtyRecoveryTarget(t *testing.T) *DatabaseStore {
	t.Helper()
	store, err := NewDatabaseStore(newSQLiteMigrationDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := store.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.database.ExecuteContext(ctx, "INSERT INTO "+migrationFenceTable+" (lock_name,fencing_token) VALUES (?,?)", migrationFenceLockName, 1); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{firstRecoveryName, secondRecoveryName} {
		if _, err := store.database.ExecuteContext(ctx, "INSERT INTO "+migrationJournalTable+
			" (name,checksum,batch,operation,state,fencing_token,started_at) VALUES (?,?,1,'apply','failed',1,CURRENT_TIMESTAMP)", name, firstChecksum); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

func TestRecoveryPreservesValidationThroughOuterLock(t *testing.T) {
	cleanupErr := errors.New("外层锁清理失败")
	for _, action := range []string{"透传", "只返回清理错误", "吸收回调错误"} {
		t.Run(action, func(t *testing.T) {
			target := newDirtyRecoveryTarget(t)
			var callbackErr error
			lock := recoveryTargetLock{Store: target, lock: func(ctx context.Context, callback func(Store) error) error {
				err := target.WithMigrationLock(ctx, func(bound Store) error {
					callbackErr = callback(bound)
					return callbackErr
				})
				switch action {
				case "只返回清理错误":
					return cleanupErr
				case "吸收回调错误":
					return nil
				default:
					return err
				}
			}}
			runner, err := NewRunner(recoveryRegistry(t), lock)
			if err != nil {
				t.Fatal(err)
			}
			err = runner.ResolveDirty(t.Context(), firstRecoveryName, RecoveryMarkApplied)
			if !errors.Is(callbackErr, ErrMigrationDirty) || !errors.Is(err, ErrMigrationDirty) || errors.Is(err, cleanupErr) != (action == "只返回清理错误") {
				t.Errorf("应同时保留校验和锁收尾结果：回调 %v，公开错误 %v", callbackErr, err)
			}
			assertRecoveryStage(t, err, RecoveryMarkApplied, true)
			history, err := target.Applied(t.Context())
			if err != nil || len(history) != 1 || history[0].Name != firstRecoveryName {
				t.Fatalf("透传的真实目标应已提交：历史 %v，错误 %v", history, err)
			}
		})
	}
}

type equivalentRecoveryFailure string

func (err equivalentRecoveryFailure) Error() string { return string(err) }
func (err equivalentRecoveryFailure) Is(other error) bool {
	return other != nil && other.Error() == err.Error()
}

func TestRecoveryRetainsPrecheckAndTargetFailuresThroughOuterLock(t *testing.T) {
	for _, phase := range []string{"预检", "目标写入"} {
		for _, action := range []string{"吸收", "替换", "等价但不含原始原因"} {
			t.Run(phase+"/"+action, func(t *testing.T) {
				target := newDirtyRecoveryTarget(t)
				// 让真实 SQLite 在写目标历史时中止，使保存点回滚且 Journal 保持原状。
				if _, err := target.database.Execute("CREATE TRIGGER reject_recovery BEFORE INSERT ON " + migrationHistoryTable +
					" BEGIN SELECT RAISE(ABORT,'recovery rejected'); END"); err != nil {
					t.Fatal(err)
				}
				var callbackErr, cleanupErr error
				if action == "替换" {
					cleanupErr = errors.New("外层锁只报告清理错误")
				}
				lock := recoveryTargetLock{Store: target, lock: func(ctx context.Context, callback func(Store) error) error {
					_ = target.WithMigrationLock(ctx, func(bound Store) error {
						callbackErr = callback(bound)
						return callbackErr
					})
					if action == "等价但不含原始原因" && callbackErr != nil {
						cleanupErr = equivalentRecoveryFailure(callbackErr.Error())
					}
					return cleanupErr
				}}
				runner, err := NewRunner(recoveryRegistry(t), lock)
				if err != nil {
					t.Fatal(err)
				}
				name := firstRecoveryName
				if phase == "预检" {
					name = "202612020003_absent"
				}
				err = runner.ResolveDirty(t.Context(), name, RecoveryMarkApplied)
				if phase == "预检" && !errors.Is(callbackErr, ErrMigrationNotDirty) {
					t.Fatalf("预检应报告目标并非 dirty：%v", callbackErr)
				}
				var sqliteErr sqlite3.Error
				if phase == "目标写入" && (!errors.As(callbackErr, &sqliteErr) || sqliteErr.ExtendedCode != sqlite3.ErrConstraintTrigger) {
					t.Fatalf("目标操作应返回 SQLite 触发器错误：%v", callbackErr)
				}
				var stage *RecoveryError
				if !errors.Is(err, callbackErr) || cleanupErr != nil && !errors.Is(err, cleanupErr) || errors.As(err, &stage) {
					t.Errorf("目标未完成时应保留业务与锁错误，不能标记恢复阶段：%v", err)
				}
				if phase == "目标写入" && !errors.As(err, &sqliteErr) || phase == "预检" && !errors.Is(err, ErrMigrationNotDirty) {
					t.Errorf("外层错误的等价判断不能代替原始业务错误链：%v", err)
				}
				entries, readErr := target.Journal(t.Context())
				if readErr != nil || len(entries) != 2 || entries[0].State != JournalFailed {
					t.Fatalf("目标 journal 应保持 failed：%v，%v", entries, readErr)
				}
			})
		}
	}
}

type borrowedRecoveryJournal struct {
	JournalStore
	tx     db.ContextualRawQueryable
	mirror *DatabaseStore
}

func (s borrowedRecoveryJournal) ResolveDirty(ctx context.Context, name string, resolution RecoveryResolution) error {
	if resolution != RecoveryMarkReverted {
		return ErrInvalidMigration
	}
	_, err := s.tx.ExecuteContext(ctx, "UPDATE "+migrationJournalTable+" SET operation=?, state=? WHERE name=?", JournalOperationRevert, JournalReverted, name)
	if err != nil || s.mirror == nil {
		return err
	}
	return s.mirror.WithMigrationLock(ctx, func(bound Store) error {
		return bound.(JournalStore).ResolveDirty(ctx, name, resolution)
	})
}

// 调用方事务可以回滚已经执行的恢复。协调库或者同名副本的提交都不能证明目标提交。
func TestRecoveryConfirmsOnlyItsOwnTransaction(t *testing.T) {
	for _, mode := range []string{"无锁接口", "独立协调锁", "同名副本提交"} {
		t.Run(mode, func(t *testing.T) {
			target := newDirtyRecoveryTarget(t)
			var auxiliary *DatabaseStore
			if mode != "无锁接口" {
				auxiliary = newDirtyRecoveryTarget(t)
			}
			ctx := t.Context()
			var recoveryErr error
			err := target.database.WithPinnedSQLConnection(ctx, func(session db.PinnedSQLConnection) error {
				return session.TransactionContext(ctx, func(tx db.ContextualRawQueryable) error {
					bound := &DatabaseStore{database: target.database, dialect: "sqlite", executor: tx}
					journal := borrowedRecoveryJournal{JournalStore: bound, tx: tx}
					if mode == "同名副本提交" {
						journal.mirror = auxiliary
					}
					opaque := struct {
						Store
						JournalStore
					}{bound, journal}
					var store Store = opaque
					if mode == "独立协调锁" {
						store = recoveryTargetLock{Store: opaque, lock: func(ctx context.Context, callback func(Store) error) error {
							return auxiliary.WithMigrationLock(ctx, func(Store) error { return callback(opaque) })
						}}
					}
					runner, err := NewRunner(recoveryRegistry(t), store)
					if err != nil {
						return err
					}
					recoveryErr = runner.ResolveDirty(ctx, firstRecoveryName, RecoveryMarkReverted)
					return recoveryErr
				})
			})
			if !errors.Is(err, ErrMigrationDirty) {
				t.Fatalf("调用方应收到后置校验错误：%v", err)
			}
			assertRecoveryStage(t, recoveryErr, RecoveryMarkReverted, false)
			entries, err := target.Journal(ctx)
			if err != nil || len(entries) != 2 || entries[0].State != JournalFailed {
				t.Fatalf("目标事务应已回滚：%v，%v", entries, err)
			}
			if mode == "独立协调锁" {
				rows, err := auxiliary.database.QueryContext(ctx, "SELECT fencing_token FROM "+migrationFenceTable+" WHERE lock_name=?", migrationFenceLockName)
				if err != nil || len(rows) != 1 || rows[0]["fencing_token"] != int64(2) {
					t.Fatalf("协调库自己的写事务应已提交：%v，%v", rows, err)
				}
			}
			if mode == "同名副本提交" {
				entries, err := auxiliary.Journal(ctx)
				if err != nil || len(entries) != 2 || entries[0].State != JournalReverted {
					t.Fatalf("副本应已独立提交：%v，%v", entries, err)
				}
			}
		})
	}
}
