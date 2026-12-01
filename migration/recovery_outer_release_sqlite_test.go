//go:build cgo

package migration

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/zhuhanxin0308/thinkgo/v3/db"
)

func singleDirtyRecoveryStore(t *testing.T, database *db.DB) *DatabaseStore {
	t.Helper()
	target, err := NewDatabaseStore(database)
	if err != nil {
		t.Fatal(err)
	}
	if err := target.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Execute("INSERT INTO "+migrationFenceTable+" (lock_name,fencing_token) VALUES (?,1)", migrationFenceLockName); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Execute("INSERT INTO "+migrationJournalTable+
		" (name,checksum,batch,operation,state,fencing_token,started_at) VALUES (?,?,1,'apply','failed',1,CURRENT_TIMESTAMP)", firstRecoveryName, firstChecksum); err != nil {
		t.Fatal(err)
	}
	return target
}

// 外部锁吸收或替换错误时，目标提交失败与提交后归还失败仍须根据真实回执加以区分。
func TestRecoveryKeepsActualSQLiteReleaseThroughOuterLock(t *testing.T) {
	replaced := errors.New("装饰器只返回自己的清理失败")
	for _, tc := range []struct {
		name      string
		committed bool
		outerErr  error
		forward   bool
	}{
		{"提交失败被吸收", false, nil, false},
		{"提交失败被替换", false, replaced, false},
		{"提交后清理失败被吸收", true, nil, false},
		{"提交后清理失败被替换", true, replaced, false},
		{"原样返回真实错误", false, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var armed atomic.Bool
			database := newSQLiteMigrationAuthorizerDB(t, func(op int, action, arg string) bool {
				if tc.committed {
					return armed.Load() && op == sqlite3.SQLITE_PRAGMA && action == "busy_timeout" && arg != "" && arg != "0"
				}
				return armed.Load() && op == sqlite3.SQLITE_TRANSACTION && action == "COMMIT"
			})
			target := singleDirtyRecoveryStore(t, database)
			ctx := t.Context()
			var nativeErr, callbackErr error
			lock := recoveryTargetLock{Store: target, lock: func(ctx context.Context, callback func(Store) error) error {
				nativeErr = target.WithMigrationLock(ctx, func(bound Store) error {
					callbackErr = callback(bound)
					return callbackErr
				})
				if tc.forward {
					return nativeErr
				}
				return tc.outerErr
			}}
			runner, err := NewRunner(recoveryRegistry(t), lock)
			if err != nil {
				t.Fatal(err)
			}
			armed.Store(true)
			err = runner.ResolveDirty(ctx, firstRecoveryName, RecoveryMarkApplied)
			armed.Store(false)
			var sqlErr sqlite3.Error
			if callbackErr != nil || errors.Is(nativeErr, ErrMigrationOutcomeUnknown) == tc.committed || !errors.As(nativeErr, &sqlErr) || sqlErr.Code != sqlite3.ErrAuth {
				t.Fatalf("目标及后验应成功，底层须保留实际收尾失败阶段：回调 %v，收尾 %v", callbackErr, nativeErr)
			}
			entries, readErr := target.Journal(ctx)
			history, historyErr := target.Applied(ctx)
			wantState, wantHistory := JournalFailed, 0
			if tc.committed {
				wantState, wantHistory = JournalApplied, 1
			}
			if readErr != nil || historyErr != nil || len(entries) != 1 || entries[0].State != wantState || len(history) != wantHistory {
				t.Fatalf("目标提交状态应与持久结果一致：%v，%v，%v，%v", entries, history, readErr, historyErr)
			}
			assertRecoveryStage(t, err, RecoveryMarkApplied, tc.committed)
			if tc.forward && errors.Unwrap(err) != nativeErr {
				t.Errorf("透明装饰器应保留单一原生错误，收到 %v", err)
			}
			if errors.Is(err, ErrMigrationOutcomeUnknown) == tc.committed || !errors.As(err, &sqlErr) || sqlErr.Code != sqlite3.ErrAuth || tc.outerErr != nil && !errors.Is(err, tc.outerErr) {
				t.Errorf("应保留实际收尾故障和装饰器错误：%v", err)
			}
		})
	}
}

// 装饰器忽略保存点的回滚故障时，原生写锁仍会回滚整笔事务并报告数据库错误。
func TestRecoveryKeepsForcedRollbackThroughOuterLock(t *testing.T) {
	var armed atomic.Bool
	database := newSQLiteMigrationAuthorizerDB(t, func(op int, action, _ string) bool {
		return armed.Load() && op == sqlite3.SQLITE_SAVEPOINT && action == "ROLLBACK"
	})
	target := singleDirtyRecoveryStore(t, database)
	ctx := t.Context()
	business := errors.New("撤销装饰器自己的操作")
	lock := recoveryTargetLock{Store: target, lock: func(ctx context.Context, callback func(Store) error) error {
		nativeErr := target.WithMigrationLock(ctx, func(bound Store) error {
			if err := callback(bound); err != nil {
				t.Fatal(err)
			}
			armed.Store(true)
			_ = bound.(*DatabaseStore).runSQLiteSavepoint(ctx, func(Executor) error { return business })
			return nil
		})
		armed.Store(false)
		var cause sqlite3.Error
		if !errors.As(nativeErr, &cause) || cause.Code != sqlite3.ErrAuth {
			t.Fatalf("原生写锁应返回保存点被拒绝的原因：%v", nativeErr)
		}
		return nil
	}}
	runner, err := NewRunner(recoveryRegistry(t), lock)
	if err != nil {
		t.Fatal(err)
	}
	err = runner.ResolveDirty(ctx, firstRecoveryName, RecoveryMarkApplied)
	assertRecoveryStage(t, err, RecoveryMarkApplied, false)
	var cause sqlite3.Error
	if !errors.As(err, &cause) || cause.Code != sqlite3.ErrAuth || errors.Is(err, ErrMigrationOutcomeUnknown) {
		t.Errorf("已成功回滚时应保留保存点的原生失败：%v", err)
	}
	entries, err := target.Journal(ctx)
	if err != nil || len(entries) != 1 || entries[0].State != JournalFailed {
		t.Fatalf("真实回滚后原始失败记录应保持：%v，%v", entries, err)
	}
}

// 锁装饰器可以转述自己的操作错误，但错误文本相同并不足以证明保存点失败的原生原因仍在链中。
func TestRecoveryKeepsSavepointCauseWhenDecoratorReturnsEquivalentError(t *testing.T) {
	var armed atomic.Bool
	database := newSQLiteMigrationAuthorizerDB(t, func(op int, action, _ string) bool {
		return armed.Load() && op == sqlite3.SQLITE_SAVEPOINT && action == "RELEASE"
	})
	target := singleDirtyRecoveryStore(t, database)
	var physical, lockErr error
	lock := recoveryTargetLock{Store: target, lock: func(ctx context.Context, callback func(Store) error) error {
		lockErr = target.WithMigrationLock(ctx, func(bound Store) error {
			if err := callback(bound); err != nil {
				t.Fatalf("主目标恢复及后置校验应先成功：%v", err)
			}
			armed.Store(true)
			physical = bound.Apply(ctx, mustMigration(t, secondRecoveryName, firstChecksum), 2)
			armed.Store(false)
			if physical == nil {
				t.Fatal("SQLite 应拒绝额外操作的保存点释放")
			}
			return equivalentRecoveryFailure(physical.Error())
		})
		return nil
	}}
	runner, err := NewRunner(recoveryRegistry(t), lock)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	recoveryErr := runner.ResolveDirty(ctx, firstRecoveryName, RecoveryMarkApplied)
	for _, result := range []error{physical, lockErr, recoveryErr} {
		var cause sqlite3.Error
		if !errors.As(result, &cause) || cause.Code != sqlite3.ErrAuth {
			t.Errorf("存储操作、原生锁及恢复回执均应保留 SQLite 拒绝原因：%T %v", result, result)
		}
	}
	assertRecoveryStage(t, recoveryErr, RecoveryMarkApplied, false)
	history, readErr := target.Applied(ctx)
	entries, journalErr := target.Journal(ctx)
	if readErr != nil || journalErr != nil || len(history) != 0 || len(entries) != 1 || entries[0].State != JournalFailed {
		t.Fatalf("主目标及装饰器的写入应已一并回滚：%v，%v，%v，%v", history, entries, readErr, journalErr)
	}
}
