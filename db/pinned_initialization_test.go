package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"runtime"
	"testing"
	"testing/synctest"

	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
)

type exitPinnedDialect struct {
	builder.Pgsql
	exit func()
}

func (dialect *exitPinnedDialect) DialectName() string {
	if dialect.exit != nil {
		dialect.exit()
	}
	return dialect.Pgsql.DialectName()
}

func TestPinnedDialectExitReleasesSession(t *testing.T) {
	failure := errors.New("方言初始化失败")
	for _, tc := range []struct {
		name string
		exit func()
		want any
	}{{"panic", func() { panic(failure) }, failure}, {"Goexit", runtime.Goexit, nil}} {
		t.Run(tc.name, func(t *testing.T) {
			state := &pinnedSQLDriverState{}
			name := fmt.Sprintf("pinned_dialect_exit_%d", pinnedSQLDriverSequence.Add(1))
			sql.Register(name, &pinnedSQLDriver{state: state})
			handle, err := sql.Open(name, "")
			if err != nil {
				t.Fatal(err)
			}
			defer handle.Close()
			handle.SetMaxOpenConns(1)
			dialect := &exitPinnedDialect{exit: tc.exit}
			database := NewDB(NewSQLConnection(handle, dialect))
			done := make(chan any, 1)
			entered := false
			go func() {
				defer func() { done <- recover() }()
				_ = database.WithPinnedSQLConnection(t.Context(), func(PinnedSQLConnection) error {
					entered = true
					return nil
				})
			}()
			if got := <-done; got != tc.want || entered {
				t.Fatalf("初始化错误改变了原退出方式，或提前进入业务回调：%v", got)
			}
			if used := handle.Stats().InUse; used != 0 {
				t.Fatalf("初始化退出后仍占用 %d 个物理会话", used)
			}
			dialect.exit = nil
			if err := database.WithPinnedSQLConnection(t.Context(), func(session PinnedSQLConnection) error {
				_, err := session.QueryContext(t.Context(), "SELECT 1")
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := database.CloseContext(t.Context()); err != nil {
				t.Fatal(err)
			}
			opened, closed, _ := state.snapshot()
			if len(opened) != len(closed) || len(closed) == 0 {
				t.Fatalf("物理会话关闭数不匹配：%v / %v", opened, closed)
			}
		})
	}
}

func TestPinnedTransactionWaitsForRollbackResult(t *testing.T) {
	businessErr := errors.New("业务失败")
	backendErr := errors.New("回滚失败")
	for _, callbackErr := range []error{nil, businessErr} {
		synctest.Test(t, func(t *testing.T) {
			backend := &blockingRollbackDriver{
				rollbackEntered: make(chan struct{}), rollbackRelease: make(chan struct{}), rollbackErr: backendErr,
			}
			name := fmt.Sprintf("pinned_cancel_rollback_%d", finalizationDriverSequence.Add(1))
			sql.Register(name, backend)
			handle, err := sql.Open(name, "")
			if err != nil {
				t.Fatal(err)
			}
			defer handle.Close()
			database := NewDB(NewSQLConnection(handle, &builder.Pgsql{}))
			child, cancel := context.WithCancel(t.Context())
			defer cancel()
			transactionReturned := make(chan struct{})
			finished := make(chan error, 1)
			go func() {
				finished <- database.WithPinnedSQLConnection(t.Context(), func(session PinnedSQLConnection) error {
					err := session.TransactionContext(child, func(ContextualRawQueryable) error {
						cancel()
						<-backend.rollbackEntered
						return callbackErr
					})
					close(transactionReturned)
					return err
				})
			}()
			<-backend.rollbackEntered
			synctest.Wait()
			select {
			case <-transactionReturned:
				t.Error("驱动仍在回滚时固定会话事务已返回")
			default:
			}
			close(backend.rollbackRelease)
			err = <-finished
			if !errors.Is(err, backendErr) || !errors.Is(err, context.Canceled) ||
				callbackErr != nil && !errors.Is(err, callbackErr) || errors.Is(err, sql.ErrTxDone) || errors.Is(err, ErrTransactionDone) {
				t.Fatalf("终结结果未保留业务、子上下文和驱动错误：%v", err)
			}
		})
	}
}

func TestPinnedRollbackKeepsDriverDiscardPolicy(t *testing.T) {
	businessErr := errors.New("业务中止")
	for _, backendErr := range []error{errors.New("回滚命令失败"), driver.ErrBadConn} {
		t.Run(backendErr.Error(), func(t *testing.T) {
			database, state := newPinnedSQLTestDatabase(t)
			state.rollbackErr = backendErr
			err := database.WithPinnedSQLConnection(t.Context(), func(session PinnedSQLConnection) error {
				txErr := session.TransactionContext(t.Context(), func(ContextualRawQueryable) error { return businessErr })
				if !errors.Is(txErr, businessErr) || !errors.Is(txErr, backendErr) {
					t.Fatalf("显式回滚未保留错误身份：%v", txErr)
				}
				_, queryErr := session.QueryContext(t.Context(), "SELECT 1")
				if errors.Is(backendErr, driver.ErrBadConn) {
					if !errors.Is(queryErr, sql.ErrConnDone) {
						t.Fatalf("坏连接仍可复用：%v", queryErr)
					}
				} else if queryErr != nil {
					t.Fatalf("普通回滚错误应保留由调用者处置会话的机会：%v", queryErr)
				}
				session.Invalidate()
				return txErr
			})
			if !errors.Is(err, backendErr) {
				t.Fatal(err)
			}
			opened, closed, _ := state.snapshot()
			if len(opened) != 1 || len(closed) != 1 || opened[0] != closed[0] {
				t.Fatalf("失效会话的物理连接没有恰好丢弃一次：%v / %v", opened, closed)
			}
		})
	}
}
