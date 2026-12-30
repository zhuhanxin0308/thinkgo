package process

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestRestartBudget(t *testing.T) {
	s := helper(t, "flapping", "exit")
	s.RestartLimit = 2
	s.RestartWindow = time.Minute
	s.Cooldown = 1200 * time.Millisecond
	m := runTestManager(t, s)
	first := waitState(t, m, s.Name, "cooldown", 1)
	if first.RetryAt == nil || *first.RetryAt <= time.Now().UnixMilli() {
		t.Fatal(first)
	}
	next := waitState(t, m, s.Name, "cooldown", 2)
	if next.Restarts != 2 {
		t.Fatal("试启失败必须重新冷却", next)
	}
	if err := m.Action("start", s.Name); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, s.Name, "cooldown", 4)
}
func TestRetiredCapacity(t *testing.T) {
	s := lifecycleSpec(t, "jobs", "long")
	m := runTestManager(t, s)
	defer os.WriteFile(m.root+string(os.PathSeparator)+"finish", nil, 0600)
	waitState(t, m, s.Name, "running", 0)
	n := lifecycleSpec(t, s.Name, "ok")
	m.Reload = func() ([]Spec, error) { return []Spec{n}, nil }
	if err := m.Action("reload", ""); err != nil {
		t.Fatal(err)
	}
	pid := m.Status()[0].PID
	n.Revision = "three"
	if err := m.Action("reload", ""); err == nil || m.Status()[0].PID != pid {
		t.Fatal("允许积压额外版本", err)
	}
}

func TestPolicyAndEnvironment(t *testing.T) {
	cfg, err := ParseConfig(map[string]any{"production": true, "defaults": map[string]any{"restart_limit": 3, "cooldown_ms": 2000, "observation_ms": 500}, "processes": map[string]any{"jobs": map[string]any{"inherit_env": []string{"ALLOW_TEST"}, "max_draining": 2}}})
	if err != nil {
		t.Fatal(err)
	}
	list, err := cfg.Configure([]Spec{helper(t, "jobs", "healthy")})
	if err != nil {
		t.Fatal(err)
	}
	s := list[0]
	if !s.RestrictEnv || s.MaxDraining != 2 || s.RestartLimit != 3 || s.Observation != time.Second/2 {
		t.Fatal(s)
	}
	t.Setenv("ALLOW_TEST", "visible")
	t.Setenv("DENY_TEST", "secret")
	t.Setenv("THINKGO_SIGNING_KEY", "private")
	raw := strings.Join(s.Environment(), "\n")
	if strings.Contains(raw, "secret") || strings.Contains(raw, "private") || !strings.Contains(raw, "ALLOW_TEST=visible") {
		t.Fatal("生产环境继承范围错误")
	}
	s.RestrictEnv = false
	raw = strings.Join(s.Environment(), "\n")
	if !strings.Contains(raw, "DENY_TEST=secret") || strings.Contains(raw, "THINKGO_SIGNING_KEY=") {
		t.Fatal("开发环境继承范围错误")
	}
	for _, name := range []string{"THINKGO_SIGNING_KEY", "BAD=ENV", ""} {
		s.InheritEnv = []string{name}
		if _, err := Plan(t.TempDir(), []Spec{s}); err == nil {
			t.Fatal("非法继承项", name)
		}
	}
}

func TestRollbackUsesSameHandoff(t *testing.T) {
	old := lifecycleSpec(t, "jobs", "ok")
	m := runTestManager(t, old)
	before := waitState(t, m, "jobs", "running", 0)
	n := old
	n.BuildID = "previous"
	n.Observation = 150 * time.Millisecond
	m.Rollback = func(context.Context) ([]Spec, func(bool), error) { return []Spec{n}, nil, nil }
	if _, err := Control(m.root, "rollback", ""); err != nil {
		t.Fatal(err)
	}
	if s := m.Status()[0]; s.PID == before.PID || !s.Ready || s.BuildID != n.BuildID {
		t.Fatal(s)
	}
}

func TestProductionAuditFailsClosed(t *testing.T) {
	m := runTestManager(t, helper(t, "a", "healthy"))
	prev := waitState(t, m, "a", "running", 0)
	m.RequireAudit = true
	m.Audit = func(string, string, string) error { return errors.New("写入失败") }
	if err := m.Action("restart", "a"); err == nil || m.Status()[0].PID != prev.PID {
		t.Fatal("审计失败仍然执行了变更")
	}
	if _, err := Control(m.root, "status", ""); err != nil {
		t.Fatal(err)
	}
	if err := m.Action("stop", ""); err != nil {
		t.Fatal("紧急停机被拦截", err)
	}
}
