package process

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestLocalLifecycleProtocol(t *testing.T) {
	b := &mailbox{directory: t.TempDir(), commands: make(chan instruction)}
	p := &child{directory: b.directory}
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), mailboxKey{}, b))
	defer cancel()
	done := make(chan error, 1)
	activated, stopped := 0, 0
	go func() {
		done <- Serve(ctx, Lifecycle{
			Check:    func(context.Context) error { return nil },
			Activate: func() error { activated++; return nil },
			Pause:    func() error { stopped++; return nil },
			Drain:    func() error { return nil },
			Stats:    func() Metrics { return Metrics{Succeeded: int64(activated)} },
		})
	}()
	for i, phase := range []string{standby, active, paused, active, draining} {
		if i > 0 {
			select {
			case b.commands <- instruction{uint64(i), phase}:
			case err := <-done:
				t.Fatal("提前退出", err)
			}
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			r, ok := p.latest()
			if ok && r.ID == uint64(i) && r.Phase == phase && r.Healthy && r.Ready == (phase == standby || phase == active) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("未收到 %s 回执 %+v", phase, r)
			}
			time.Sleep(receiptPoll)
		}
	}
	if err := <-done; err != nil || activated != 2 || stopped != 2 {
		t.Fatal(err, activated, stopped)
	}
}
func TestRunAndParentCancellation(t *testing.T) {
	root := t.TempDir()
	s := helper(t, "child", "healthy")
	c, cancel := context.WithCancel(t.Context())
	cmd := exec.CommandContext(c, s.Command[0], s.Command[1:]...)
	cmd.Env = append(os.Environ(), "THINKGO_TEST_CHILD=yes", "ROLE=healthy")
	if err := BindParent(cmd); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := cmd.Wait(); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	s.Disabled = true
	if Run(t.Context(), root, s, nil) == nil {
		t.Fatal("运行了禁用的进程")
	}
	s.Disabled = false
	if err := Run(c, root, s, nil); err != nil {
		t.Fatal(err)
	}
	s.Env["ROLE"] = "exit"
	if Run(t.Context(), root, s, nil) == nil {
		t.Fatal("忽略外部程序的异常退出")
	}
	if err := Run(c, root, Spec{}, nil); err == nil {
		t.Fatal("接受空命令")
	}
}
func TestLockContentionAndRecovery(t *testing.T) {
	root := t.TempDir()
	unlock, err := TryLock(root, "one")
	if err != nil || unlock == nil {
		t.Fatal(err)
	}
	if second, err := TryLock(filepath.Join(root, "."), "one"); err != nil || second != nil {
		t.Fatal("另一个版本同时获得独占任务锁", err)
	}
	unlock()
	again, err := TryLock(root, "one")
	if err != nil || again == nil {
		t.Fatal(err)
	}
	again()
}
func TestMultiWorkerRollback(t *testing.T) {
	a := lifecycleSpec(t, "a", "ok")
	b := lifecycleSpec(t, "b", "ok")
	b.DependsOn = []string{"a"}
	m := runTestManager(t, a, b)
	waitState(t, m, b.Name, "running", 0)
	old := m.Status()
	a.BuildID = "next"
	b.Env = map[string]string{"THINKGO_TEST_CHILD": "yes", "ROLE": "fail-start"}
	committed := true
	m.Upgrade = func(context.Context) ([]Spec, func(bool), error) {
		return []Spec{a, b}, func(success bool) { committed = success }, nil
	}
	if _, err := Control(m.root, "upgrade", ""); err == nil || committed {
		t.Fatal("第二个组件失败后仍提交了升级")
	}
	for _, s := range old {
		got := waitState(t, m, s.Name, "running", 0)
		if got.PID != s.PID || !got.Ready {
			t.Fatal("未恢复原组件", got)
		}
	}
}

func TestDrainActionAndStatus(t *testing.T) {
	s := lifecycleSpec(t, "jobs", "long")
	m := runTestManager(t, s)
	defer func() { _ = os.WriteFile(filepath.Join(m.root, "finish"), nil, 0600) }()
	waitState(t, m, s.Name, "running", 0)
	if _, err := Control(m.root, "drain", s.Name); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, s.Name, draining, 0)
	if err := m.Action("restart", s.Name); err == nil {
		t.Fatal("排空时应拒绝抢占式重启")
	}
	if err := os.WriteFile(filepath.Join(m.root, "finish"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, s.Name, "stopped", 0)
}

func TestUnreadyDuringRuntimeDoesNotRestart(t *testing.T) {
	s := lifecycleSpec(t, "source", "transient")
	s.Health = Probe{Type: "heartbeat", Interval: reportInterval, Failures: 2}
	m := runTestManager(t, s)
	status := waitState(t, m, s.Name, "running", 0)
	path := filepath.Join(m.root, "offline")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(4 * reportInterval)
	if got := m.Status()[0]; got.Ready || got.PID != status.PID || got.Restarts != 0 {
		t.Fatal("短暂依赖故障导致误报或重启", got)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	limit := time.Now().Add(3 * reportInterval)
	for !m.Status()[0].Ready && time.Now().Before(limit) {
		time.Sleep(receiptPoll)
	}
	if got := m.Status()[0]; !got.Ready || got.PID != status.PID {
		t.Fatal("依赖恢复后未就绪", got)
	}
}

func TestShutdownWhileOldGenerationDrains(t *testing.T) {
	old := lifecycleSpec(t, "jobs", "long")
	root := t.TempDir()
	m, err := NewManager(root, []Spec{old}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()
	defer func() { _ = os.WriteFile(filepath.Join(root, "finish"), nil, 0600) }()
	waitState(t, m, "jobs", "running", 0)
	m.Reload = func() ([]Spec, error) { return []Spec{lifecycleSpec(t, "jobs", "new")}, nil }
	if err = m.Action("reload", ""); err != nil {
		t.Fatal(err)
	}
	cancel()
	deadline := time.Now().Add(3 * time.Second)
	for m.Status()[0].State != "stopped" && time.Now().Before(deadline) {
		time.Sleep(receiptPoll)
	}
	if states := m.Status(); len(states) != 2 || states[0].State != "stopped" || states[0].Active != 0 || states[1].State != draining {
		t.Fatal("停机时新实例仍在领取任务，或错误终止旧任务", states)
	}
	if err := os.WriteFile(filepath.Join(root, "finish"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("排空后未退出")
	}
}
