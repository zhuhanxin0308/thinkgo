package driver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/winfile"
)

// 同一驱动的所有排队操作共享各自从入口开始的获取期限，不能在本地锁之后重新计时。
func TestFileSessionSameInstanceWaitBudget(t *testing.T) {
	driver, _ := newTestFileDriver(t)
	var id string
	for candidate := 0; ; candidate++ {
		id = fmt.Sprintf("wait-budget-%d", candidate)
		if driver.mutationGuardPath(id) == driver.shardGuardPath(0) {
			break
		}
	}
	const original = "已经提交的会话"
	if err := driver.Write(id, original); err != nil {
		t.Fatal(err)
	}

	// 独立文件描述符模拟正常的其他进程持锁，不在 Session 回调中制造阻塞。
	held, release, released := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		released <- winfile.WithGuard(context.Background(), driver.mutationGuardPath(id), func() error {
			close(held)
			<-release
			return nil
		})
	}()
	select {
	case <-held:
	case err := <-released:
		t.Fatalf("建立外部持锁者失败: %v", err)
	}
	var updated atomic.Bool
	operations := []struct {
		name string
		run  func() error
	}{
		{"读取", func() error { _, _, err := driver.Read(id); return err }},
		{"写入", func() error { return driver.Write(id, "不应写入") }},
		{"删除", func() error { return driver.Delete(id) }},
		{"原子更新", func() error {
			return driver.Update(id, func(string, bool) (string, bool, error) {
				updated.Store(true)
				return "不应提交", false, nil
			})
		}},
		{"全量清理", driver.Clear},
		{"回收", func() error { _, err := driver.GC(time.Hour); return err }},
	}
	type result struct {
		name string
		err  error
	}
	results := make(chan result, len(operations))
	start := make(chan struct{})
	for _, operation := range operations {
		go func() {
			<-start
			results <- result{operation.name, operation.run()}
		}()
	}
	close(start)

	// 真实内核等待需要真实时钟；余量仅容纳调度，不能扩展生产获取预算。
	const schedulingAllowance = 2 * time.Second
	timer := time.NewTimer(fileSessionLockWait + schedulingAllowance)
	defer timer.Stop()
	completed := make([]result, 0, len(operations))
wait:
	for len(completed) < len(operations) {
		select {
		case current := <-results:
			completed = append(completed, current)
		case <-timer.C:
			break wait
		}
	}
	withinBudget := len(completed)
	close(release)
	if err := <-released; err != nil {
		t.Errorf("释放外部锁失败: %v", err)
	}
	for len(completed) < len(operations) {
		completed = append(completed, <-results)
	}
	if withinBudget != len(operations) {
		t.Errorf("只有 %d/%d 个操作在一次获取预算内结束", withinBudget, len(operations))
	}
	for _, current := range completed {
		if !errors.Is(current.err, ErrSessionLockTimeout) || !errors.Is(current.err, context.DeadlineExceeded) {
			t.Errorf("%s 未在获取期限内拒绝: %v", current.name, current.err)
		}
	}
	if updated.Load() {
		t.Error("超时的更新进入了业务回调")
	}
	if actual, found, err := driver.Read(id); err != nil || !found || actual != original {
		t.Fatalf("获取超时改变已提交的会话: %q, found=%v, err=%v", actual, found, err)
	}
	if err := driver.Write(id, "恢复后正常写入"); err != nil {
		t.Fatalf("超时残留了所有权: %v", err)
	}
}

// 等待本地门禁的调用不打开额外文件；取消后释放的门禁仍可正常使用。
func TestFileSessionLocalWaitDoesNotOpenGuard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		driver, _ := newTestFileDriver(t)
		const shard = 0
		gate := driver.keyLocks[shard]
		gate <- struct{}{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		called := false
		finished := make(chan error, 1)
		go func() {
			finished <- driver.withMutationGuard(ctx, shard, func() error { called = true; return nil })
		}()
		// 这里仅等待本地通道稳定阻塞，真实内核锁的竞争由上一个集成测试验证。
		synctest.Wait()
		if _, err := os.Stat(driver.shardGuardPath(shard)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("本地排队的调用提前创建了内核锁文件: %v", err)
		}
		cancel()
		err := <-finished
		if !errors.Is(err, context.Canceled) || called || len(gate) != 1 {
			t.Fatalf("本地等待取消破坏所有权: error=%v, called=%v, owners=%d", err, called, len(gate))
		}
		<-gate
		if err := driver.withMutationGuard(context.Background(), shard, func() error { return nil }); err != nil {
			t.Fatalf("取消后无法重新获取门禁: %v", err)
		}
		if len(gate) != 0 {
			t.Fatal("正常操作完成后没有释放本地门禁")
		}
	})
}
