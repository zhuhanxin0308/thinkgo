//go:build cgo

package migration

import (
	"context"
	"errors"
	"testing"
)

// 调用方可借出尚未结算的实际写会话，Runner 返回时仍只有保存点的结果。
func TestRecoveryLeavesOpenNativeTransactionToCaller(t *testing.T) {
	for _, tc := range []struct {
		name       string
		otherDirty bool
	}{{"单一目标", false}, {"目标外仍有阻断", true}} {
		t.Run(tc.name, func(t *testing.T) {
			target := newDirtyRecoveryTarget(t)
			ctx := t.Context()
			if !tc.otherDirty {
				if _, err := target.database.ExecuteContext(ctx, "DELETE FROM "+migrationJournalTable+" WHERE name=?", secondRecoveryName); err != nil {
					t.Fatal(err)
				}
			}
			var result error
			err := target.WithMigrationLock(ctx, func(bound Store) error {
				// 嵌套业务由调用方最外层持锁，内部只把同一个原生目标交给 Runner。
				borrowed := recoveryTargetLock{Store: bound, lock: func(_ context.Context, callback func(Store) error) error {
					return callback(bound)
				}}
				runner, err := NewRunner(recoveryRegistry(t), borrowed)
				if err != nil {
					return err
				}
				result = runner.ResolveDirty(ctx, firstRecoveryName, RecoveryMarkApplied)
				if tc.otherDirty {
					if !errors.Is(result, ErrMigrationDirty) {
						t.Errorf("后验应保留另一条 dirty：%v", result)
					}
					assertRecoveryStage(t, result, RecoveryMarkApplied, false)
				} else if result != nil {
					t.Errorf("尚未离开外部事务的正常目标不应报告失败：%v", result)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			history, err := target.Applied(ctx)
			if err != nil || len(history) != 1 || history[0].Name != firstRecoveryName {
				t.Fatalf("外层自行结算后目标应已落盘：%v，%v", history, err)
			}
			if tc.otherDirty {
				// 公开错误描述当时的观察，外层后来的 COMMIT 不能改写已经返回的报告。
				assertRecoveryStage(t, result, RecoveryMarkApplied, false)
			}
		})
	}
}

// 外锁可自行吸收异常，但已被原生锁回滚的恢复不能被误报为正常成功。
func TestRecoveryRetainsRollbackWhenOuterLockCatchesExit(t *testing.T) {
	for _, exit := range []string{"panic", "goexit"} {
		t.Run(exit, func(t *testing.T) {
			target := newDirtyRecoveryTarget(t)
			ctx := t.Context()
			if _, err := target.database.Execute("DELETE FROM "+migrationJournalTable+" WHERE name=?", secondRecoveryName); err != nil {
				t.Fatal(err)
			}
			marker := errors.New("外部锁主动退出")
			lock := recoveryTargetLock{Store: target, lock: func(ctx context.Context, callback func(Store) error) error {
				observation := observeMigrationExit(t, ctx, func() error {
					return target.WithMigrationLock(ctx, func(bound Store) error {
						if err := callback(bound); err != nil {
							return err
						}
						return exitMigrationCallback(exit, marker)
					})
				})
				if observation.returned || exit == "panic" && observation.recovered != marker || exit == "goexit" && observation.continued {
					t.Fatalf("原生锁没有保留既有的异常传播行为：%+v", observation)
				}
				return nil
			}}
			runner, err := NewRunner(recoveryRegistry(t), lock)
			if err != nil {
				t.Fatal(err)
			}
			err = runner.ResolveDirty(ctx, firstRecoveryName, RecoveryMarkApplied)
			assertRecoveryStage(t, err, RecoveryMarkApplied, false)
			if errors.Is(err, ErrMigrationOutcomeUnknown) {
				t.Fatalf("成功执行的回滚应有明确结局：%v", err)
			}
			history, readErr := target.Applied(ctx)
			journal, journalErr := target.Journal(ctx)
			if readErr != nil || journalErr != nil || len(history) != 0 || len(journal) != 1 || journal[0].State != JournalFailed {
				t.Fatalf("已回滚目标的历史与 journal 不正确：%v，%v，%v，%v", history, readErr, journal, journalErr)
			}
		})
	}
}
