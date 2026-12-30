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

const fixtureMode = "THINKGO_TEST_RECOVERY_MODE" // 进程树测试子进程的入口标识。
func TestOrphanFixture(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{exe, "-test.run=^TestOrphanFixture$"}
	switch os.Getenv(fixtureMode) {
	case "manager":
		m, err := NewManager(".", []Spec{{Name: "tool", Command: args, Env: map[string]string{fixtureMode: "tool"}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err = m.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
	case "tool":
		cmd := exec.Command(exe, args[1:]...)
		cmd.Env = append(os.Environ(), fixtureMode+"=descendant")
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
	case "descendant":
		release, err := TryLock(".", "descendant")
		if err != nil || release == nil {
			t.Fatal(err)
		}
		defer release()
		if err := os.WriteFile("online", nil, 0600); err != nil {
			t.Fatal(err)
		}
		for missing("cleanup") {
			time.Sleep(30 * time.Millisecond)
		}
	}
}

func TestOrphanCleanup(t *testing.T) {
	root := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestOrphanFixture$")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), fixtureMode+"=manager")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		if t.Failed() {
			_ = os.WriteFile(filepath.Join(root, "cleanup"), nil, 0600)
			time.Sleep(200 * time.Millisecond)
		}
	}()
	deadline := time.Now().Add(10 * time.Second)
	for missing(filepath.Join(root, "online")) {
		if time.Now().After(deadline) {
			t.Fatal("未启动外部程序后代")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	deadline = time.Now().Add(3 * time.Second)
	for {
		release, err := TryLock(root, "descendant")
		if err != nil {
			t.Fatal(err)
		}
		if release != nil {
			release()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("管理器意外退出后遗留外部程序后代")
		}
		time.Sleep(20 * time.Millisecond)
	}
	m, err := NewManager(root, []Spec{helper(t, "next", "healthy")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	closeControl, err := m.listen()
	if err != nil {
		t.Fatal("管理器崩溃后不能重新获得项目锁", err)
	}
	closeControl()
}

func TestLifecycleChecksAndCancellation(t *testing.T) {
	if Serve(t.Context(), Lifecycle{}) == nil {
		t.Fatal("接受不完整的生命周期")
	}
	root := t.TempDir()
	spec := helper(t, "main", "healthy")
	spec.Handoff = true
	spec.Managed = false
	if _, err := Plan(root, []Spec{spec}); err == nil {
		t.Fatal("非托管进程声明交接")
	}
	spec.Handoff = false
	spec.Managed = true
	m := runTestManager(t, spec)
	waitState(t, m, spec.Name, "running", 0)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ControlContext(ctx, m.root, "status", ""); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := m.Action("upgrade", ""); err == nil {
		t.Fatal("未注册构建器时应拒绝升级")
	}
	if err := m.Run(t.Context()); err == nil {
		t.Fatal("重复运行管理器")
	}
}
