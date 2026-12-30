package process

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// 两个任务各自等待放行，暂停后仍须执行到结束。
func TestDrainProgressChild(t *testing.T) {
	if os.Getenv("THINKGO_TEST_CHILD") != "yes" {
		return
	}
	ctx, cancel := ChildContext(context.Background())
	defer cancel()
	var tasks sync.WaitGroup
	var mu sync.Mutex
	var metrics Metrics
	err := Serve(ctx, Lifecycle{
		Check: func(context.Context) error { return nil },
		Activate: func() error {
			for _, path := range []string{"first", "last"} {
				mu.Lock()
				metrics.Active++
				mu.Unlock()
				tasks.Go(func() {
					for missing(path) {
						time.Sleep(receiptPoll)
					}
					now := time.Now().UnixMilli()
					mu.Lock()
					metrics.Active--
					metrics.Succeeded++
					metrics.LastFinishedAt = &now
					mu.Unlock()
				})
			}
			return nil
		},
		Pause: func() error {
			if os.Getenv("ROLE") == "refuse" {
				return errors.New("拒绝暂停")
			}
			return nil
		},
		Drain: func() error {
			err := os.WriteFile("waiting", nil, 0600)
			tasks.Wait()
			return err
		},
		Stats: func() Metrics {
			mu.Lock()
			defer mu.Unlock()
			return metrics
		},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func progressSpec(t *testing.T, mode string) Spec {
	s := lifecycleSpec(t, "jobs", mode)
	s.Command[1] = "-test.run=^TestDrainProgressChild$"
	return s
}

func TestShutdownDoesNotConfirmFailedPause(t *testing.T) {
	old := lifecycleSpec(t, "jobs", "old")
	dependent := lifecycleSpec(t, "consumer", "ok")
	dependent.DependsOn = []string{old.Name}
	m := runTestManager(t, old, dependent)
	defer markGuardFile(t, m, "first")
	defer markGuardFile(t, m, "last")
	waitState(t, m, dependent.Name, "running", 0)
	next := progressSpec(t, "refuse")
	dependent.Env = map[string]string{"THINKGO_TEST_CHILD": "yes", "ROLE": "fail-start"}
	m.Upgrade = func(context.Context) ([]Spec, func(bool), error) { return []Spec{next, dependent}, nil, nil }
	if err := m.Action("upgrade", ""); err == nil {
		t.Fatal("候选激活失败后仍然提交")
	}
	candidate := waitState(t, m, old.Name, "pause_failed", 0)
	if err := m.Action("stop", ""); err != nil {
		t.Fatal(err)
	}
	// 子进程收到管道关闭通知后仍在等待两个任务结束，不能据此确认停领。
	deadline := time.Now().Add(guardTimeout)
	for missing(filepath.Join(m.root, "waiting")) {
		if time.Now().After(deadline) {
			t.Fatal("未收到停机通知")
		}
		time.Sleep(receiptPoll)
	}
	for _, s := range m.Status() {
		if s.PID == candidate.PID && s.State == "pause_failed" && s.DrainAt == nil {
			return
		}
	}
	t.Fatal("管理器把停机通知当成了停领确认", m.Status())
}

func TestDrainProgress(t *testing.T) {
	for _, action := range []string{"drain", "upgrade"} {
		t.Run(action, func(t *testing.T) {
			s := progressSpec(t, "progress")
			s.DrainWarn = dependencyPoll
			m := runTestManager(t, s)
			defer markGuardFile(t, m, "first")
			defer markGuardFile(t, m, "last")
			start := waitState(t, m, s.Name, "running", 0)
			if start.Active != 2 || start.HeartbeatAt == nil {
				t.Fatal("未启动两个任务", start)
			}
			name := s.Name
			if action == "upgrade" {
				name = ""
				next := lifecycleSpec(t, s.Name, "new")
				next.Observation = dependencyPoll
				m.Upgrade = func(context.Context) ([]Spec, func(bool), error) { return []Spec{next}, nil, nil }
			}
			if err := m.Action(action, name); err != nil {
				t.Fatal(err)
			}
			// 确认管理器已读到排空期间的首轮回执，再完成第一个任务。
			before := waitDrainUpdate(t, m, start, 2)
			markGuardFile(t, m, "first")
			after := waitDrainUpdate(t, m, before, 1)
			if *after.DrainAt != *before.DrainAt || after.Succeeded != 1 || after.LastFinishedAt == nil {
				t.Fatal("在途计数与排空状态不一致", after)
			}
			markGuardFile(t, m, "last")
			if action == "drain" {
				final := waitState(t, m, s.Name, "stopped", 0)
				if final.Active != 0 || final.Succeeded != 2 || final.LastFinishedAt == nil || *final.LastFinishedAt <= *after.LastFinishedAt {
					t.Fatal("停止后未保留最后一个任务的结果", final)
				}
			}
		})
	}
}

func waitDrainUpdate(t *testing.T, m *Manager, before Status, active int64) Status {
	t.Helper()
	deadline := time.Now().Add(guardTimeout)
	for time.Now().Before(deadline) {
		got := waitState(t, m, before.Name, draining, 0)
		if got.PID != before.PID || got.Ready || got.DrainAt == nil {
			t.Fatal("旧实例排空状态错误", got)
		}
		if got.Active == active && got.HeartbeatAt != nil && *got.HeartbeatAt > *got.DrainAt && *got.HeartbeatAt > *before.HeartbeatAt {
			return got
		}
		time.Sleep(receiptPoll)
	}
	t.Fatalf("排空回执未更新为 %d 个在途任务，当前状态 %+v", active, m.Status())
	return Status{}
}

func TestDrainWaitsForLastReportAndPreservesErrors(t *testing.T) {
	b := mailbox{directory: filepath.Join(t.TempDir(), "missing")}
	ticks := make(chan time.Time)
	drainErr := errors.New("排空失败")
	done := make(chan error, 1)
	go func() {
		done <- b.drain(receipt{}, Lifecycle{
			Drain: func() error {
				// 无缓冲发送确保最后一次上报已开始，回执目录不存在将导致写入失败。
				ticks <- time.Now()
				return drainErr
			},
			Stats: func() Metrics { return Metrics{} },
		}, ticks)
	}()
	err := handoffResult(t, done)
	if !errors.Is(err, drainErr) || !errors.Is(err, os.ErrNotExist) {
		t.Fatal("未等待最后一次回执并保留两项错误", err)
	}
}
