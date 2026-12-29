package process

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/dotenvtest"
)

func TestProcessHelper(t *testing.T) {
	if os.Getenv("THINKGO_TEST_CHILD") != "yes" {
		return
	}
	switch os.Getenv("ROLE") {
	case "exit":
		os.Exit(4)
	case "healthy":
		fmt.Println("healthy child")
		var input [1]byte
		_, _ = os.Stdin.Read(input[:])
		os.Exit(0)
	case "stuck":
		time.Sleep(time.Minute)
	}
	os.Exit(3)
}
func helper(t *testing.T, name, role string) Spec {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Spec{Name: name, Managed: true, Command: []string{exe, "-test.run=^TestProcessHelper$"}, Env: map[string]string{"THINKGO_TEST_CHILD": "yes", "ROLE": role}, StopTimeout: time.Second, RestartDelay: time.Millisecond * 20}
}
func TestPlan(t *testing.T) {
	a, b := helper(t, "a", "healthy"), helper(t, "b", "healthy")
	b.DependsOn = []string{"a"}
	specs, err := Plan(t.TempDir(), []Spec{b, a})
	if err != nil || len(specs) != 2 || specs[0].Name != "a" {
		t.Fatal(err, specs)
	}
	for _, list := range [][]Spec{{a, a}, {b}, {{Name: "bad name", Command: a.Command}}, {{Name: "empty"}}, {{Name: "missing", Command: []string{"not-found-thinkgo-test-command"}}}, {{Name: "bad", Command: a.Command, Restart: "invalid"}}} {
		if _, err := Plan(t.TempDir(), list); err == nil {
			t.Fatal("未拒绝无效进程", list)
		}
	}
	a.DependsOn = []string{"b"}
	if _, err := Plan(t.TempDir(), []Spec{a, b}); err == nil {
		t.Fatal("未拒绝循环依赖")
	}
}
func waitState(t *testing.T, m *Manager, name, state string, minRestarts int) Status {
	t.Helper()
	end := time.Now().Add(8 * time.Second)
	for time.Now().Before(end) {
		for _, s := range m.Status() {
			if s.Name == name && s.State == state && s.Restarts >= minRestarts {
				return s
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("状态未达预期 %v", m.Status())
	return Status{}
}
func TestManager(t *testing.T) {
	root := t.TempDir()
	a, b, c := helper(t, "a", "healthy"), helper(t, "b", "exit"), helper(t, "c", "exit")
	b.DependsOn = []string{"a"}
	c.Restart = Never
	var log bytes.Buffer
	m, err := NewManager(root, []Spec{b, a, c}, &log)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()
	first := waitState(t, m, "a", "running", 0)
	waitState(t, m, "b", "backoff", 1)
	waitState(t, m, "c", "stopped", 0)
	if err := m.Action("stop", "b"); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, "b", "stopped", 1)
	if err := m.Action("restart", "a"); err != nil {
		t.Fatal(err)
	}
	next := waitState(t, m, "a", "running", 1)
	if first.PID == next.PID {
		t.Fatal("未更换进程")
	}
	if err := m.Action("stop", "unknown"); err == nil {
		t.Fatal("接受未知进程")
	}
	if err := m.Action("invalid", "a"); err == nil {
		t.Fatal("接受未知操作")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("关闭超时")
	}
	if log.Len() == 0 {
		t.Fatal("未记录进程日志")
	}
}
func TestProbes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	for _, probe := range []Probe{{Type: "http", Target: srv.URL}, {Type: "tcp", Target: addr}} {
		if err := probe.check(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if (Probe{Type: "http", Target: srv.URL + "/bad"}).check(t.Context()) == nil {
		t.Fatal("错误就绪")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if (Probe{Type: "tcp", Target: addr}).check(ctx) == nil {
		t.Fatal("取消后不应继续探测")
	}
}
func TestEnvironmentFile(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, ".env")
	if err := dotenvtest.WriteFile(path, []byte("ROLE=done\n")); err != nil {
		t.Fatal(err)
	}
	a := helper(t, "service", "healthy")
	a.EnvFile = ".env"
	plan, err := Plan(root, []Spec{a})
	if err != nil || plan[0].Env["ROLE"] != "healthy" {
		t.Fatal(err)
	}
	a.EnvFile = "missing"
	if _, err := Plan(root, []Spec{a}); err == nil {
		t.Fatal("缺失环境文件被忽略")
	}
}
