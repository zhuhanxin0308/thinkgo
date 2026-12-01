package db

import (
	"context"
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

func TestPreparingStatementSettlesAfterDriverExit(t *testing.T) {
	failure := errors.New("准备中断")
	for _, goexit := range []bool{false, true} {
		connection, state := newConcurrentStatementCacheConnection(t)
		entered := make(chan struct{})
		release := make(chan struct{})
		var first atomic.Bool
		state.prepareHook = func() error {
			if first.Swap(true) {
				return nil
			}
			close(entered)
			<-release
			if goexit {
				runtime.Goexit()
			}
			panic(failure)
		}
		const query = "SELECT id FROM orders"
		exited := make(chan any, 1)
		go func() {
			defer func() { exited <- recover() }()
			_, _ = connection.Query(query)
		}()
		<-entered
		waited := make(chan error, 1)
		go func() {
			_, err := connection.Query(query)
			waited <- err
		}()
		deadline := time.Now().Add(statementConcurrencyDeadline)
		for {
			connection.statementMu.RLock()
			users := connection.statements[query].users
			connection.statementMu.RUnlock()
			if users == 2 {
				break
			}
			if time.Now().After(deadline) {
				close(release)
				t.Fatal("等待者没有获得租约")
			}
			runtime.Gosched()
		}
		close(release)
		if recovered := <-exited; !goexit && recovered != failure || goexit && recovered != nil {
			t.Fatalf("创建者异常语义改变：%v", recovered)
		}
		select {
		case err := <-waited:
			if err == nil {
				t.Fatal("等待者未收到本次准备失败")
			}
		case <-time.After(statementConcurrencyDeadline):
			t.Fatal("准备拥有者退出后未唤醒等待者")
		}
		if _, err := connection.Query(query); err != nil {
			t.Fatalf("后续调用不能重新准备：%v", err)
		}
		closed := make(chan error, 1)
		go func() { closed <- connection.Close() }()
		select {
		case err := <-closed:
			if err != nil || state.closes.Load() != 1 {
				t.Fatalf("关闭错误：%v，底层语句关闭数=%d", err, state.closes.Load())
			}
		case <-time.After(statementConcurrencyDeadline):
			t.Fatal("仍有未归还的语句缓存租约")
		}
	}
}

type prepareClassificationContext struct {
	context.Context
	afterPrepare atomic.Bool
	classify     func()
}

func (ctx *prepareClassificationContext) Err() error {
	if ctx.afterPrepare.Swap(false) {
		ctx.classify()
	}
	return ctx.Context.Err()
}

func TestPrepareErrorClassificationSettlesOutsideCacheLock(t *testing.T) {
	failure := errors.New("驱动未能准备语句")
	for _, mode := range []string{"普通错误", "panic", "Goexit"} {
		connection, state := newConcurrentStatementCacheConnection(t)
		ctx := &prepareClassificationContext{Context: t.Context()}
		var locked bool
		ctx.classify = func() {
			locked = !connection.statementMu.TryRLock()
			if !locked {
				connection.statementMu.RUnlock()
			}
			switch mode {
			case "panic":
				panic(failure)
			case "Goexit":
				runtime.Goexit()
			}
		}
		var first atomic.Bool
		state.prepareHook = func() error {
			if first.Swap(true) {
				return nil
			}
			ctx.afterPrepare.Store(true)
			return failure
		}
		const sql = "SELECT value FROM orders"
		var result error
		exited := make(chan any, 1)
		go func() {
			defer func() { exited <- recover() }()
			_, result = connection.QueryContext(ctx, sql)
		}()
		recovered := <-exited
		if locked {
			t.Fatalf("%s：持有语句缓存锁时调用了外部 Context.Err", mode)
		}
		if mode == "panic" && recovered != failure || mode != "panic" && recovered != nil || mode == "普通错误" && !errors.Is(result, failure) {
			t.Fatalf("%s：原始退出语义改变：%v / %v", mode, recovered, result)
		}
		if _, err := connection.Query(sql); err != nil {
			t.Fatalf("%s：失败后不能重新准备：%v", mode, err)
		}
		closed := make(chan error, 1)
		go func() { closed <- connection.Close() }()
		select {
		case err := <-closed:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(statementConcurrencyDeadline):
			t.Fatalf("%s：语句准备失败后仍有未结算的租约", mode)
		}
	}
}

type preparedLeaseContext struct {
	context.Context
	afterPrepare atomic.Bool
	exit         func()
}

func (ctx *preparedLeaseContext) Done() <-chan struct{} {
	if ctx.afterPrepare.Swap(false) {
		ctx.exit()
	}
	return ctx.Context.Done()
}

func TestPreparedLeaseReturnedIfContextExitsBeforeQuery(t *testing.T) {
	failure := errors.New("读取就绪状态中断")
	for _, mode := range []string{"panic", "Goexit"} {
		connection, state := newConcurrentStatementCacheConnection(t)
		ctx := &preparedLeaseContext{Context: t.Context()}
		ctx.exit = func() {
			if mode == "panic" {
				panic(failure)
			}
			runtime.Goexit()
		}
		state.prepareHook = func() error {
			ctx.afterPrepare.Store(true)
			return nil
		}
		const query = "SELECT value FROM orders"
		exited := make(chan any, 1)
		go func() {
			defer func() { exited <- recover() }()
			_, _ = connection.QueryContext(ctx, query)
		}()
		if result := <-exited; mode == "panic" && result != failure || mode == "Goexit" && result != nil {
			t.Fatalf("%s：上下文退出语义改变：%v", mode, result)
		}
		// 准备已经完成，下一次查询仍可命中缓存，随后关闭应回收这一条语句。
		if _, err := connection.Query(query); err != nil || state.prepares.Load() != 1 {
			t.Fatalf("%s：已准备的语句不可继续使用：%v", mode, err)
		}
		closed := make(chan error, 1)
		go func() { closed <- connection.Close() }()
		select {
		case err := <-closed:
			if err != nil || state.closes.Load() != 1 {
				t.Fatalf("%s：语句关闭不完整：%d / %v", mode, state.closes.Load(), err)
			}
		case <-time.After(statementConcurrencyDeadline):
			t.Fatalf("%s：等待查询的上下文退出后仍有未交付的租约", mode)
		}
	}
}
