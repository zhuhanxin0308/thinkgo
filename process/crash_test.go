package process

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

const crashStageEnv = "THINKGO_TEST_CRASH_STAGE" // 独立测试管理器要停留的交接阶段。

func TestCrashHost(t *testing.T) {
	stage := os.Getenv(crashStageEnv)
	if stage == "" {
		return
	}
	old, next := lifecycleSpec(t, "work", "ok"), lifecycleSpec(t, "work", "new")
	old.Env["THINKGO_TEST_LEASE"] = "old"
	next.Env["THINKGO_TEST_LEASE"] = "next"
	next.StopTimeout = 15 * time.Second
	switch stage {
	case "preparing":
		next.Env["ROLE"] = "blocked"
	case "paused":
		next.Env["ROLE"] = "slow-start"
	case "draining":
		old.Env["ROLE"] = "long"
		next.Observation = 150 * time.Millisecond
	}
	m, err := NewManager(".", []Spec{old}, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.Upgrade = func(context.Context) ([]Spec, func(bool), error) { return []Spec{next}, nil, nil }
	go func() {
		wait := time.NewTicker(receiptPoll)
		defer wait.Stop()
		for range wait.C {
			if m.Status()[0].Ready {
				break
			}
		}
		_ = m.Action("upgrade", "")
	}()
	if err = m.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestManagerCrashAcrossHandoff(t *testing.T) {
	for _, stage := range []string{"preparing", "paused", "observing", "draining"} {
		t.Run(stage, func(t *testing.T) {
			root := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestCrashHost$")
			cmd.Dir = root
			cmd.Env = append(os.Environ(), crashStageEnv+"="+stage)
			if err = cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			}()
			found := false
			for !found && ctx.Err() == nil {
				time.Sleep(receiptPoll)
				reply, e := ControlContext(ctx, root, "status", "")
				if e != nil || missing(filepath.Join(root, "old")) || missing(filepath.Join(root, "next")) {
					continue
				}
				for _, s := range reply.Processes {
					if s.State == stage {
						found = true
					}
				}
			}
			if !found {
				t.Fatal("未进入交接阶段", stage)
			}
			if err = cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			_ = cmd.Wait()
			for _, key := range []string{"old", "next"} {
				for {
					unlock, err := TryLock(root, key)
					if err != nil {
						t.Fatal(err)
					}
					if unlock != nil {
						unlock()
						break
					}
					if ctx.Err() != nil {
						t.Fatal("进程仍残留", key)
					}
					time.Sleep(receiptPoll)
				}
			}
			m, err := NewManager(root, []Spec{helper(t, "next", "healthy")}, nil)
			if err != nil {
				t.Fatal(err)
			}
			closeControl, err := m.listen()
			if err != nil {
				t.Fatal("未能重新取得管理权", err)
			}
			closeControl()
		})
	}
}
