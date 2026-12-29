package process

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLifecycleChild(t *testing.T) {
	if os.Getenv("THINKGO_TEST_CHILD") != "yes" {
		return
	}
	ctx, cancel := ChildContext(context.Background())
	defer cancel()
	mode := os.Getenv("ROLE")
	if key := os.Getenv("THINKGO_TEST_LEASE"); key != "" {
		release, err := TryLock(".", key)
		if err != nil || release == nil {
			t.Fatal("实例锁不可用", err)
		}
		defer release()
		if err := os.WriteFile(key, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if mode == "crash" {
		os.Exit(17)
	}
	running := false
	err := Serve(ctx, Lifecycle{
		Check: func(context.Context) error {
			if mode == "reject" || mode == "blocked" && missing("release") || mode == "transient" && !missing("offline") {
				return errors.New("依赖未就绪")
			}
			return nil
		},
		Activate: func() error {
			switch mode {
			case "slow-start":
				time.Sleep(650 * time.Millisecond)
			case "brief":
				time.AfterFunc(250*time.Millisecond, cancel)
			}
			if mode == "fail-start" {
				return errors.New("启动失败")
			}
			running = true
			if mode == "open-after-activate" {
				return os.WriteFile("listening", nil, 0600)
			}
			return nil
		},
		Pause: func() error {
			if mode == "transient" || mode == "dependent" {
				_ = os.WriteFile(mode+".paused", nil, 0600)
			}
			if mode == "refuse" && missing("permit") {
				return errors.New("暂停失败")
			}
			if mode == "early" {
				time.AfterFunc(100*time.Millisecond, cancel)
			}
			running = false
			return nil
		},
		Drain: func() error {
			for mode == "long" && missing("finish") {
				time.Sleep(time.Millisecond * 10)
			}
			return nil
		},
		Stats: func() Metrics {
			if running {
				if !missing(mode + ".pending") {
					_ = os.Rename(mode+".pending", mode+".handled")
				}
				return Metrics{Active: 1}
			}
			return Metrics{}
		},
	})
	if err != nil {
		os.Exit(4)
	}
}
func missing(file string) bool { _, err := os.Stat(file); return os.IsNotExist(err) }

func lifecycleSpec(t *testing.T, name, mode string) Spec {
	s := helper(t, name, mode)
	s.Command[1] = "-test.run=^TestLifecycleChild$"
	s.Handoff = true
	return s
}

func runTestManager(t *testing.T, specs ...Spec) *Manager {
	m, err := NewManager(t.TempDir(), specs, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Error("管理器关闭超时")
		}
	})
	return m
}

func TestHandoffRetainsUnreadyAndDraining(t *testing.T) {
	original := lifecycleSpec(t, "jobs", "long")
	original.StopTimeout = 100 * time.Millisecond
	m := runTestManager(t, original)
	finish := func() {
		if err := os.WriteFile(filepath.Join(m.root, "finish"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	defer finish()
	old := waitState(t, m, "jobs", "running", 0)
	if !old.Ready || old.Active != 1 || old.HeartbeatAt == nil {
		t.Fatalf("缺少真实就绪信号 %+v", old)
	}
	for _, mode := range []string{"crash", "reject", "fail-start"} {
		m.Reload = func() ([]Spec, error) { return []Spec{lifecycleSpec(t, "jobs", mode)}, nil }
		if err := m.Action("reload", ""); err == nil {
			t.Fatal("切入故障版本", mode)
		}
		s := waitState(t, m, "jobs", "running", 0)
		if s.PID != old.PID || !s.Ready {
			t.Fatal("原进程未恢复", s)
		}
	}
	m.Reload = func() ([]Spec, error) { return []Spec{lifecycleSpec(t, "jobs", "new")}, nil }
	if err := m.Action("reload", ""); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * original.StopTimeout)
	states := m.Status()
	if len(states) != 2 || states[0].PID == old.PID || !states[0].Ready || states[1].PID != old.PID || states[1].State != "draining" {
		t.Fatal(states)
	}
	finish()
	deadline := time.Now().Add(3 * time.Second)
	for len(m.Status()) != 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond * 10)
	}
	if len(m.Status()) != 1 {
		t.Fatal("排空完成未回收")
	}
	m.Reload = func() ([]Spec, error) { return nil, nil }
	if err := m.Action("reload", ""); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(4 * time.Second)
	for len(m.Status()) != 0 && time.Now().Before(deadline) {
		time.Sleep(receiptPoll)
	}
	if reply, err := Control(m.root, "status", ""); err != nil || len(reply.Processes) != 0 {
		t.Fatal(reply, err)
	}
}
func TestCannotHandoffUnknownProcess(t *testing.T) {
	a := helper(t, "service", "healthy")
	m := runTestManager(t, a)
	before := waitState(t, m, a.Name, "running", 0)
	a.Revision = "different"
	m.Reload = func() ([]Spec, error) { return []Spec{a}, nil }
	if err := m.Action("reload", ""); err == nil || m.Status()[0].PID != before.PID {
		t.Fatal("无交接能力时应保留旧版", err)
	}
}
func TestDependencyNeedsWorkerSignal(t *testing.T) {
	s := lifecycleSpec(t, "source", "blocked")
	a := helper(t, "consumer", "healthy")
	a.DependsOn = []string{s.Name}
	m := runTestManager(t, s, a)
	waitState(t, m, s.Name, "starting", 0)
	time.Sleep(2 * dependencyPoll)
	if states := m.Status(); states[0].Ready || states[1].PID != 0 {
		t.Fatal(states)
	}
	if err := os.WriteFile(filepath.Join(m.root, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, a.Name, "running", 0)
}
