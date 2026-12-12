package migration

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/db"
)

type ensureWaitExecutor struct {
	Executor
	calls            atomic.Int32
	entered, release chan struct{}
}

func (e *ensureWaitExecutor) QueryContext(context.Context, string, ...interface{}) ([]map[string]interface{}, error) {
	if e.calls.Add(1) == 1 {
		close(e.entered)
		<-e.release
	}
	return []map[string]interface{}{{"present": 1}}, nil
}

func TestDatabaseStoreEnsureWaitHonorsCallerContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		exec := &ensureWaitExecutor{entered: make(chan struct{}), release: make(chan struct{})}
		store := &DatabaseStore{database: db.NewDB(nil), dialect: "postgres", executor: exec}
		done := make(chan error, 1)
		go func() { done <- store.Ensure(t.Context()) }()
		<-exec.entered
		defer func() {
			close(exec.release)
			if err := <-done; err != nil {
				t.Error(err)
			}
			if err := store.Ensure(t.Context()); err != nil {
				t.Error(err)
			}
		}()
		for _, mode := range []string{"already", "queued", "deadline"} {
			ctx, cancel := context.WithCancel(t.Context())
			want := context.Canceled
			if mode == "already" {
				cancel()
			}
			if mode == "deadline" {
				cancel()
				ctx, cancel = context.WithTimeout(t.Context(), time.Second)
				want = context.DeadlineExceeded
			}
			returned := make(chan error, 1)
			go func() { returned <- store.Ensure(ctx) }()
			synctest.Wait()
			if mode == "deadline" {
				time.Sleep(time.Second)
			} else {
				cancel()
			}
			synctest.Wait()
			select {
			case err := <-returned:
				if !errors.Is(err, want) {
					t.Errorf("%s: got %v, want %v", mode, err, want)
				}
			default:
				t.Errorf("%s: 取消后仍在等待首个调用", mode)
			}
			cancel()
		}
		if got := exec.calls.Load(); got != 1 {
			t.Errorf("取消等待者进入了 SQL: calls=%d", got)
		}
	})
}
