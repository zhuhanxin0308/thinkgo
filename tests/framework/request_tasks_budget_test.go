package framework_test

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
)

// TestRequestTaskShutdownUsesActiveBudgets 验证预算随活跃租约变化，不受最后接纳任务影响。
func TestRequestTaskShutdownUsesActiveBudgets(t *testing.T) {
	for _, operational := range []bool{false, true} {
		for _, releaseShort := range []bool{false, true} {
			synctest.Test(t, func(t *testing.T) {
				const longBudget = time.Second
				const shortBudget = time.Millisecond
				app := &framework.App{}
				longTask, err := app.AcquireRequestTask(2, longBudget)
				if err != nil {
					t.Fatal(err)
				}
				var shortTask *framework.RequestTask
				if operational {
					shortTask, err = app.AcquireOperationalRequestTask(shortBudget)
				} else {
					shortTask, err = app.AcquireRequestTask(2, shortBudget)
				}
				if err != nil {
					t.Fatal(err)
				}
				if releaseShort {
					shortTask.Release()
				}
				closed := make(chan error, 1)
				go func() { closed <- app.Close() }()
				synctest.Wait()
				time.Sleep(longBudget / 2)
				synctest.Wait()
				select {
				case err := <-closed:
					t.Errorf("长任务预算内不得提前结束关闭: %v", err)
				default:
				}
				shortTask.Release()
				longTask.Release()
				synctest.Wait()
				select {
				case err := <-closed:
					if err != nil {
						t.Errorf("任务完成后关闭失败: %v", err)
					}
				default:
				}
				if err := app.Close(); err != nil {
					t.Fatal(err)
				}
				if snapshot := app.RequestTaskSnapshot(); snapshot.ShutdownTimeouts != 0 || snapshot.Completed != 2 || app.State() != framework.ApplicationStateClosed {
					t.Fatalf("预算内排空应成功关闭且不记停机超时：%+v，状态=%s", snapshot, app.State())
				}
			})
		}
	}
}

// TestRequestTaskReleasedBudgetDoesNotExtendClose 验证已完成长任务不会延长剩余短任务预算。
func TestRequestTaskReleasedBudgetDoesNotExtendClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const shortBudget = time.Millisecond
		app := &framework.App{}
		shortTask, err := app.AcquireRequestTask(2, shortBudget)
		if err != nil {
			t.Fatal(err)
		}
		longTask, err := app.AcquireRequestTask(2, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		longTask.Release()
		start := time.Now()
		err = app.Close()
		if !errors.Is(err, framework.ErrRequestTasksPending) || time.Since(start) != shortBudget {
			t.Errorf("已释放任务不得支配关闭窗口: elapsed=%v err=%v", time.Since(start), err)
		}
		shortTask.Release()
		if err := app.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

// 同一租约的句柄副本只能归还一次，不能释放另一任务持有的停机屏障或延长其预算。
func TestRequestTaskCopiesShareRelease(t *testing.T) {
	for _, name := range []string{"业务任务", "运维任务"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				app := &framework.App{}
				const shortBudget = time.Millisecond
				pending, err := app.AcquireRequestTask(2, shortBudget)
				if err != nil {
					t.Fatal(err)
				}
				defer pending.Release()
				var task *framework.RequestTask
				if name == "运维任务" {
					task, err = app.AcquireOperationalRequestTask(time.Hour)
				} else {
					task, err = app.AcquireRequestTask(2, time.Hour)
				}
				if err != nil {
					t.Fatal(err)
				}
				duplicate := *task
				go task.Release()
				go duplicate.Release()
				synctest.Wait()

				if snapshot := app.RequestTaskSnapshot(); snapshot.Active != 1 || snapshot.Operational != 0 || snapshot.Completed != 1 {
					t.Errorf("归还同一租约后仍应保留另一个任务：%+v", snapshot)
				}
				start := time.Now()
				if err := app.Close(); !errors.Is(err, framework.ErrRequestTasksPending) || time.Since(start) != shortBudget {
					t.Fatalf("停机必须只等待剩余任务的预算：耗时=%v 错误=%v", time.Since(start), err)
				}
				pending.Release()
				if err := app.Close(); err != nil {
					t.Fatalf("剩余任务归还后应能关闭：%v", err)
				}
			})
		})
	}
}
