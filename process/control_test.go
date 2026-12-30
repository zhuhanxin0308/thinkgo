package process

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestControlLifecycle(t *testing.T) {
	base := t.TempDir()
	if _, err := Control(base, "status", ""); err == nil {
		t.Fatal("无管理器时不应成功")
	}
	first := helper(t, "main", "healthy")
	first.Managed = true
	other := helper(t, "dependent", "healthy")
	other.Managed = true
	other.DependsOn = []string{"main"}
	m, err := NewManager(base, []Spec{first}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	next := []Spec{first, other}
	m.Reload = func() ([]Spec, error) { return next, nil }
	stopped := make(chan error, 1)
	go func() { stopped <- m.Run(ctx) }()
	pid := waitState(t, m, "main", "running", 0).PID
	second, err := NewManager(base, []Spec{first}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = second.Run(ctx); err == nil {
		t.Fatal("同项目重复启动")
	}
	if _, err := Control(base, "reload", ""); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, "dependent", "running", 0)
	snapshot, err := Control(base, "status", "main")
	if err != nil || len(snapshot.Processes) != 1 || snapshot.Processes[0].PID != pid {
		t.Fatal(snapshot, err)
	}
	if _, err := Control(base, "status", "missing"); err == nil {
		t.Fatal("未拒绝未知进程")
	}
	if _, err := Control(base, "logs", "missing"); err == nil {
		t.Fatal("未拒绝未知进程")
	}
	if reply, err := Control(base, "logs", "main"); err != nil || reply.Logs == "" {
		t.Fatal(reply, err)
	}
	if _, err := Control(base, "stop", "dependent"); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, "dependent", "stopped", 0)
	if _, err := Control(base, "start", "dependent"); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, "dependent", "running", 1)
	if _, err = Control(base, "stop", ""); err != nil {
		t.Fatal(err)
	}
	if err = <-stopped; err != nil {
		t.Fatal(err)
	}
}

func TestConfigPolicies(t *testing.T) {
	probes, err := ParseConfig(map[string]any{"processes": map[string]any{"svc": map[string]any{
		"health":    map[string]any{"type": "process", "interval_ms": 800},
		"readiness": map[string]any{"type": "http", "target": "http://127.0.0.1:8000/ready", "failures": 2},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	planned, err := probes.Configure([]Spec{helper(t, "svc", "healthy")})
	if err != nil {
		t.Fatal(err)
	}
	checked, err := Plan(t.TempDir(), planned)
	if err != nil || checked[0].Health.Interval != 800*time.Millisecond || checked[0].Readiness.Type != "http" {
		t.Fatal(err, checked)
	}
	cfg, err := ParseConfig(map[string]any{"schedule": map[string]any{"enabled": "auto", "mode": "cluster", "namespace": "example"}, "queue": map[string]any{"enabled": true}, "defaults": map[string]any{"stop_timeout_ms": 1500, "restart": "on-failure"}, "processes": map[string]any{"queue:work": map[string]any{"instances": 2}, "one": map[string]any{"depends_on": []string{Queue}}}})
	if err != nil {
		t.Fatal(err)
	}
	list, err := cfg.Configure([]Spec{{Name: Queue}, {Name: "one"}})
	if err != nil || len(list) != 3 || len(list[2].DependsOn) != 2 || list[0].StopTimeout != 1500*time.Millisecond || list[0].Restart != OnFailure {
		t.Fatal(list, err)
	}
	if _, err = cfg.Configure(nil); err == nil {
		t.Fatal("缺少队列消费者")
	}
	for _, value := range []map[string]any{
		{"unknown": true}, {"queue": map[string]any{"enabled": "yes"}}, {"schedule": map[string]any{"mode": "bad"}},
		{"schedule": map[string]any{"mode": "cluster"}}, {"defaults": map[string]any{"instances": 2}},
		{"queue": map[string]any{"concurrency": -1}},
	} {
		if _, err := ParseConfig(value); err == nil {
			t.Fatal("无效配置被接受", value)
		}
	}
	cfg, err = ParseConfig(map[string]any{"processes": map[string]any{Schedule: map[string]any{"instances": 2}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = cfg.Configure([]Spec{{Name: Schedule}}); err == nil {
		t.Fatal("调度器不允许多副本")
	}
}

func TestHealthRestart(t *testing.T) {
	spec := helper(t, "probe", "stuck")
	spec.Health = Probe{Type: "heartbeat", Interval: 20 * time.Millisecond, Failures: 1}
	spec.StopTimeout = 50 * time.Millisecond
	m, err := NewManager(t.TempDir(), []Spec{spec}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()
	waitState(t, m, "probe", "running", 1)
	cancel()
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "beat")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(heartbeatKey, file)
	if err := Heartbeat(); err != nil {
		t.Fatal(err)
	}
}
