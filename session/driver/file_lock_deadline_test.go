package driver

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 同一实例的分片队列、全量操作和独立实例的内核等待必须共用生产获取期限。
// 暂停已获锁的回调只用于模拟持锁 I/O；等待者超时不能撤销其原子提交。
func TestFileSessionAcquisitionDeadlineIncludesLocalQueues(t *testing.T) {
	store, directory := newTestFileDriver(t)
	other, err := NewFile(directory)
	if err != nil {
		t.Fatal(err)
	}
	const id, independentID = "deadline-held", "deadline-free"
	if store.mutationGuardPath(id) == store.mutationGuardPath(independentID) {
		t.Fatal("测试数据必须位于两个不同分片")
	}
	if err := store.Write(id, "initial"); err != nil {
		t.Fatal(err)
	}
	entered, released := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(released) })
	heldDone := make(chan error, 1)
	go func() {
		heldDone <- store.Update(id, func(current string, found bool) (string, bool, error) {
			close(entered)
			<-released
			if !found || current != "initial" {
				return "", false, errors.New("已获锁的写者读到错误初值")
			}
			return "committed", false, nil
		})
	}()
	select {
	case <-entered:
	case err := <-heldDone:
		t.Fatalf("初始写者在进入持锁回调前退出：%v", err)
	}
	var waiters sync.WaitGroup
	t.Cleanup(func() {
		release()
		waiters.Wait()
		if err := <-heldDone; err != nil {
			t.Errorf("获取期限不应取消已获锁的提交: %v", err)
		}
	})
	if err := store.Write(independentID, "independent"); err != nil {
		t.Fatal(err)
	}
	var callbackEntered atomic.Bool
	operations := []struct {
		name string
		run  func() error
	}{
		{"Read", func() error { _, _, err := store.Read(id); return err }},
		{"Write", func() error { return store.Write(id, "unexpected") }},
		{"Delete", func() error { return store.Delete(id) }},
		{"Update", func() error {
			return store.Update(id, func(string, bool) (string, bool, error) {
				callbackEntered.Store(true)
				return "unexpected", false, nil
			})
		}},
		{"Clear", store.Clear},
		{"GC", func() error { _, err := store.GC(time.Nanosecond); return err }},
		{"独立实例", func() error { _, _, err := other.Read(id); return err }},
	}
	type result struct {
		name string
		err  error
	}
	started := make(chan struct{}, len(operations))
	results := make(chan result, len(operations))
	for _, operation := range operations {
		waiters.Go(func() {
			started <- struct{}{}
			results <- result{operation.name, operation.run()}
		})
	}
	for range operations {
		<-started
	}
	// 只给调度和释放原生锁保留余量，不改动生产的十五秒预算。
	const schedulingGrace = 5 * time.Second
	deadline := time.NewTimer(fileSessionLockWait + schedulingGrace)
	defer deadline.Stop()
	completed := 0
	for completed < len(operations) {
		select {
		case outcome := <-results:
			completed++
			if !errors.Is(outcome.err, ErrSessionLockTimeout) {
				t.Errorf("%s 应在获取期限内退出，实际为 %v", outcome.name, outcome.err)
			}
		case <-deadline.C:
			t.Errorf("持有者尚未释放时仅有 %d/%d 个等待者退出，本地排队没有计入预算", completed, len(operations))
			release()
			waiters.Wait()
			return
		}
	}
	if callbackEntered.Load() {
		t.Error("未获准的 Update 执行了业务回调")
	}
	// 超时的全量操作不能提前删除其他分片，且所有本地令牌必须已归还。
	if value, found, err := store.Read(independentID); err != nil || !found || value != "independent" {
		t.Errorf("全量操作超时后仍改动了数据: value=%q found=%t err=%v", value, found, err)
	}
	release()
	waiters.Wait()
	// 后续 Read 与已获锁写者串行完成，也证明截止后的提交仍可成功。
	if value, found, err := store.Read(id); err != nil || !found || value != "committed" {
		t.Fatalf("超时后未恢复正常读取: value=%q found=%t err=%v", value, found, err)
	}
	if err := store.Clear(); err != nil {
		t.Fatalf("超时后未恢复全分片操作: %v", err)
	}
}
