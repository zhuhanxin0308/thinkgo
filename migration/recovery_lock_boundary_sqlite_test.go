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

type transactionalRecoveryLock struct {
	Store
	lock func(context.Context, func(Store) error) error
}

const (
	boundaryFirst  = "202612010001_first"
	boundarySecond = "202612010002_second"
	boundaryFence  = int64(2)
)

func newDirtyRecoveryDatabase(t *testing.T, database *db.DB) (*DatabaseStore, *Registry) {
	t.Helper()
	store, err := NewDatabaseStore(database)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.database.Execute("INSERT INTO "+migrationFenceTable+" (lock_name,fencing_token) VALUES (?,?)", migrationFenceLockName, boundaryFence); err != nil {
		t.Fatal(err)
	}
	registry := NewRegistry()
	for _, name := range []string{boundaryFirst, boundarySecond} {
		if err := registry.Register(mustMigration(t, name, firstChecksum)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.database.Execute("INSERT INTO "+migrationJournalTable+
			" (name,checksum,batch,operation,state,fencing_token,started_at) VALUES (?,?,1,'apply','failed',1,CURRENT_TIMESTAMP)", name, firstChecksum); err != nil {
			t.Fatal(err)
		}
	}
	return store, registry
}

func (s transactionalRecoveryLock) WithMigrationLock(ctx context.Context, operation func(Store) error) error {
	return s.lock(ctx, operation)
}

// 第三方锁按业务回调结局决定目标事务，另一数据库的协调锁可以独立提交。
func TestRecoveryRespectsTargetTransactionBoundary(t *testing.T) {
	for _, coordinated := range []bool{false, true} {
		label := "目标事务按回调回滚"
		if coordinated {
			label = "协调库提交但目标库回滚"
		}
		t.Run(label, func(t *testing.T) {
			target, registry := newDirtyRecoveryDatabase(t, newSQLiteMigrationDatabase(t))
			targetDB := target.database
			var callbackErr error
			rollback := errors.New("业务库要求回滚")
			runTarget := func(ctx context.Context, operation func(Store) error) error {
				return targetDB.WithPinnedSQLConnection(ctx, func(session db.PinnedSQLConnection) error {
					return session.TransactionContext(ctx, func(tx db.ContextualRawQueryable) error {
						bound := &DatabaseStore{
							database: targetDB, dialect: "sqlite", executor: tx, session: session, fencingToken: boundaryFence, sqliteLocked: true,
						}
						callbackErr = operation(bound)
						if coordinated {
							return errors.Join(rollback, callbackErr)
						}
						return callbackErr
					})
				})
			}
			lock := runTarget
			var coordinator *DatabaseStore
			if coordinated {
				var err error
				coordinator, err = NewDatabaseStore(newSQLiteMigrationDatabase(t))
				if err != nil {
					t.Fatal(err)
				}
				lock = func(ctx context.Context, operation func(Store) error) error {
					return coordinator.WithMigrationLock(ctx, func(Store) error { return runTarget(ctx, operation) })
				}
			}
			runner, err := NewRunner(registry, transactionalRecoveryLock{Store: target, lock: lock})
			if err != nil {
				t.Fatal(err)
			}
			err = runner.ResolveDirty(t.Context(), boundaryFirst, RecoveryMarkApplied)
			if !errors.Is(callbackErr, ErrMigrationDirty) || !errors.Is(err, ErrMigrationDirty) ||
				errors.Is(err, ErrRecoveryCommitted) || !errors.Is(err, ErrMigrationOutcomeUnknown) || errors.Is(err, rollback) != coordinated {
				t.Errorf("恢复后置错误与目标事务结局不符：回调 %v，公开结果 %v", callbackErr, err)
			}
			history, readErr := target.Applied(t.Context())
			if readErr != nil || len(history) != 0 {
				t.Errorf("目标事务应已回滚：history=%v，错误 %v", history, readErr)
			}
			entries, readErr := target.Journal(t.Context())
			if readErr != nil || len(entries) != 2 || entries[0].State != JournalFailed || entries[1].State != JournalFailed {
				t.Errorf("目标 journal 应保持恢复前状态：%v，%v", entries, readErr)
			}
			if coordinated {
				rows, err := coordinator.database.Query("SELECT fencing_token FROM " + migrationFenceTable)
				if err != nil || len(rows) != 1 || rows[0]["fencing_token"] != int64(1) {
					t.Fatalf("协调库自己的事务应提交：%v，%v", rows, err)
				}
			}
		})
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

// 调用方事务的回滚独立于 Runner 的加锁能力，也独立于同名副本的真实提交。
func TestRecoveryInCallerTransactionRemainsUnconfirmed(t *testing.T) {
	for _, label := range []string{"无锁接口", "有锁接口及独立副本"} {
		t.Run(label, func(t *testing.T) {
			var mirror *DatabaseStore
			if label == "有锁接口及独立副本" {
				mirror, _ = newDirtyRecoveryDatabase(t, newSQLiteMigrationDatabase(t))
			}
			checkBorrowedRecovery(t, mirror)
		})
	}
}

func checkBorrowedRecovery(t *testing.T, mirror *DatabaseStore) {
	t.Helper()
	target, registry := newDirtyRecoveryDatabase(t, newSQLiteMigrationDatabase(t))
	var operationErr error
	err := target.database.WithPinnedSQLConnection(t.Context(), func(session db.PinnedSQLConnection) error {
		return session.TransactionContext(t.Context(), func(tx db.ContextualRawQueryable) error {
			bound := &DatabaseStore{database: target.database, executor: tx, dialect: "sqlite"}
			var store Store = struct {
				Store
				JournalStore
			}{bound, borrowedRecoveryJournal{JournalStore: bound, tx: tx, mirror: mirror}}
			if mirror != nil {
				targetStore := store
				store = transactionalRecoveryLock{Store: targetStore, lock: func(_ context.Context, callback func(Store) error) error {
					return callback(targetStore)
				}}
			}
			runner, err := NewRunner(registry, store)
			if err != nil {
				return err
			}
			operationErr = runner.ResolveDirty(t.Context(), boundaryFirst, RecoveryMarkReverted)
			return operationErr
		})
	})
	if !errors.Is(err, ErrMigrationDirty) || !errors.Is(operationErr, ErrMigrationOutcomeUnknown) || errors.Is(operationErr, ErrRecoveryCommitted) {
		t.Errorf("借用事务的操作不能提前报告已提交：%v，%v", operationErr, err)
	}
	entries, err := target.Journal(t.Context())
	if err != nil || len(entries) != 2 || entries[0].State != JournalFailed {
		t.Fatalf("调用方回滚后目标状态应保持 failed：%v，%v", entries, err)
	}
	if mirror != nil {
		entries, err := mirror.Journal(t.Context())
		if err != nil || len(entries) != 2 || entries[0].State != JournalReverted {
			t.Fatalf("同名副本应已独立提交：%v，%v", entries, err)
		}
	}
}

func TestRecoveryReadFailureAfterObservedSQLiteCommit(t *testing.T) {
	var reads atomic.Int32
	database := newSQLiteMigrationAuthorizerDB(t, func(operation int, table, column string) bool {
		return operation == sqlite3.SQLITE_READ && table == migrationHistoryTable && column == "applied_at" && reads.Add(1) == 2
	})
	target, registry := newDirtyRecoveryDatabase(t, database)
	// 装饰器只负责加锁，将实际执行恢复的原生绑定存储原样交给 Runner。
	lock := transactionalRecoveryLock{Store: target, lock: func(ctx context.Context, callback func(Store) error) error {
		return target.WithMigrationLock(ctx, callback)
	}}
	runner, err := NewRunner(registry, lock)
	if err != nil {
		t.Fatal(err)
	}
	err = runner.ResolveDirty(t.Context(), boundaryFirst, RecoveryMarkApplied)
	var cause sqlite3.Error
	if !errors.As(err, &cause) || cause.Code != sqlite3.ErrAuth || !errors.Is(err, ErrRecoveryCommitted) || errors.Is(err, ErrMigrationOutcomeUnknown) {
		t.Errorf("已确认的物理提交应与后置读取失败一同报告：%v", err)
	}
	history, err := target.Applied(t.Context())
	if err != nil || len(history) != 1 || history[0].Name != boundaryFirst {
		t.Fatalf("目标历史实际未提交：%v，%v", history, err)
	}
}

// 自定义目标即使本次恰好原样转发，公开接口也不足以证明其权威提交一定来自同一数据库。
func TestOpaqueRecoveryStoreRequiresCommitEvidence(t *testing.T) {
	target, registry := newDirtyRecoveryDatabase(t, newSQLiteMigrationDatabase(t))
	runner, err := NewRunner(registry, decoratedSQLiteStore{target})
	if err != nil {
		t.Fatal(err)
	}
	err = runner.ResolveDirty(t.Context(), boundaryFirst, RecoveryMarkApplied)
	if !errors.Is(err, ErrMigrationDirty) || !errors.Is(err, ErrMigrationOutcomeUnknown) || errors.Is(err, ErrRecoveryCommitted) {
		t.Errorf("不透明存储应保留后置错误及未能确认的目标结局：%v", err)
	}
	history, err := target.Applied(t.Context())
	if err != nil || len(history) != 1 || history[0].Name != boundaryFirst {
		t.Fatalf("真实存储仍应遵循自己的提交策略：%v，%v", history, err)
	}
}
