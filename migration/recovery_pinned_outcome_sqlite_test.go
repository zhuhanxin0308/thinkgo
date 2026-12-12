//go:build cgo

package migration

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/mattn/go-sqlite3"
)

// 锁已提交并恢复设置后，固定连接仍须报告调用方的取消。外部装饰器不能覆盖该结果。
func TestRecoveryKeepsPinnedConnectionOutcomeAfterPhysicalRelease(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var armed atomic.Bool
	database := newSQLiteMigrationAuthorizerDB(t, func(op int, action, arg string) bool {
		if armed.Load() && op == sqlite3.SQLITE_PRAGMA && action == "busy_timeout" && arg != "" && arg != "0" {
			cancel()
		}
		return false
	})
	target, err := NewDatabaseStore(database)
	if err != nil {
		t.Fatal(err)
	}
	if err := target.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecuteContext(ctx, "INSERT INTO "+migrationFenceTable+" (lock_name,fencing_token) VALUES (?,1)", migrationFenceLockName); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecuteContext(ctx, "INSERT INTO "+migrationJournalTable+
		" (name,checksum,batch,operation,state,fencing_token,started_at) VALUES (?,?,1,'apply','failed',1,CURRENT_TIMESTAMP)", firstRecoveryName, firstChecksum); err != nil {
		t.Fatal(err)
	}
	var original error
	lock := recoveryTargetLock{Store: target, lock: func(ctx context.Context, callback func(Store) error) error {
		original = target.WithMigrationLock(ctx, callback)
		return nil
	}}
	runner, err := NewRunner(recoveryRegistry(t), lock)
	if err != nil {
		t.Fatal(err)
	}
	armed.Store(true)
	err = runner.ResolveDirty(ctx, firstRecoveryName, RecoveryMarkApplied)
	armed.Store(false)
	if !errors.Is(original, context.Canceled) {
		t.Fatalf("原生锁已经返回固定连接报告的取消：%v", original)
	}
	history, readErr := target.Applied(t.Context())
	if readErr != nil || len(history) != 1 || history[0].Name != firstRecoveryName {
		t.Fatalf("目标应已在取消前真实提交：%v，%v", history, readErr)
	}
	assertRecoveryStage(t, err, RecoveryMarkApplied, true)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("已提交目标丢失了真实固定连接的收尾错误：%v", err)
	}
}
