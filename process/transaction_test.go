package process

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRefusedDrainNeverReportsSuccess(t *testing.T) {
	s := lifecycleSpec(t, "jobs", "refuse")
	m := runTestManager(t, s)
	pid := waitState(t, m, s.Name, "running", 0).PID
	if _, err := Control(m.root, "drain", s.Name); err == nil {
		t.Error("未确认停领就返回成功")
	}
	if got := m.Status()[0]; got.State != "running" || !got.Ready || got.PID != pid {
		t.Error(got)
	}
	if err := os.WriteFile(filepath.Join(m.root, "permit"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.Action("drain", s.Name); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, s.Name, "stopped", 0)
	if err := m.Action("drain", s.Name); err != nil {
		t.Fatal("重复排空应幂等", err)
	}
}

func TestEarlyExitDuringHandoff(t *testing.T) {
	s := lifecycleSpec(t, "jobs", "early")
	m := runTestManager(t, s)
	waitState(t, m, s.Name, "running", 0)
	next := lifecycleSpec(t, "jobs", "slow-start")
	next.StopTimeout = 3 * time.Second
	m.Reload = func() ([]Spec, error) { return []Spec{next}, nil }
	if err := m.Action("reload", ""); err != nil {
		t.Fatal(err)
	}
	waitProcessCount(t, m, 1)
	if got := m.Status(); len(got) != 1 || !got[0].Ready {
		t.Fatal("退出结果未被正确共享", got)
	}
}

func TestReadinessMayRequireActivation(t *testing.T) {
	dir := t.TempDir()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if missing(filepath.Join(dir, "listening")) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	s := lifecycleSpec(t, "listener", "open-after-activate")
	s.Directory = dir
	s.Readiness = Probe{Type: "http", Target: server.URL, Interval: dependencyPoll}
	m := runTestManager(t, s)
	until := time.Now().Add(3 * time.Second)
	for !m.Status()[0].Ready && time.Now().Before(until) {
		time.Sleep(receiptPoll)
	}
	if !m.Status()[0].Ready {
		t.Fatal("监听端口需要先激活才能就绪", m.Status())
	}
}

func TestStabilityRestoresOldWorker(t *testing.T) {
	old := lifecycleSpec(t, "jobs", "ok")
	m := runTestManager(t, old)
	before := waitState(t, m, old.Name, "running", 0)
	m.Upgrade = func(context.Context) ([]Spec, func(bool), error) {
		return []Spec{lifecycleSpec(t, old.Name, "brief")}, nil, nil
	}
	if err := m.Action("upgrade", ""); err == nil {
		t.Fatal("上线了短暂就绪后退出的候选程序")
	}
	if got := m.Status()[0]; got.PID != before.PID || !got.Ready {
		t.Fatal(got)
	}
}

func TestRejectedRollbackWaitsForPauseConfirmation(t *testing.T) {
	a, b := lifecycleSpec(t, "a", "old"), lifecycleSpec(t, "b", "ok")
	b.DependsOn = []string{"a"}
	other := helper(t, "unrelated", "healthy")
	m := runTestManager(t, a, b, other)
	waitState(t, m, "b", "running", 0)
	waitState(t, m, other.Name, "running", 0)
	before := m.Status()
	next := lifecycleSpec(t, "a", "refuse")
	b.Env = map[string]string{"THINKGO_TEST_CHILD": "yes", "ROLE": "fail-start"}
	m.Upgrade = func(context.Context) ([]Spec, func(bool), error) { return []Spec{next, b, other}, nil, nil }
	defer markGuardFile(t, m, "permit")
	err := handoffResult(t, startHandoff(m, "upgrade"))
	if err == nil || strings.Contains(err.Error(), "已隔离") || !strings.Contains(err.Error(), "仍可能领取") {
		t.Error("未准确报告候选进程仍可能领取任务", err)
	}
	candidate := waitState(t, m, a.Name, "pause_failed", 0)
	if s := m.Status(); s[0].Ready || s[1].Ready || candidate.Ready || candidate.HeartbeatAt == nil || candidate.Active == 0 {
		t.Fatal("未保留候选停领失败状态", s)
	}
	if err := m.Action("start", "a"); err == nil {
		t.Fatal("恢复期间不允许抢占")
	}
	if err := m.Action("start", other.Name); err != nil {
		t.Fatal("无关角色不应被锁住", err)
	}
	// 候选仍在处理工作。等待它再收到一次暂停指令，确认旧版未抢占。
	markGuardFile(t, m, "old.pending")
	markGuardFile(t, m, "refuse.pending")
	deadline := time.Now().Add(guardTimeout)
	for {
		got := waitState(t, m, a.Name, "pause_failed", 0)
		if !missing(filepath.Join(m.root, "refuse.handled")) && got.HeartbeatAt != nil && *got.HeartbeatAt > *candidate.HeartbeatAt {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("候选拒绝暂停后未如实显示在途工作", got)
		}
		time.Sleep(receiptPoll)
	}
	if !missing(filepath.Join(m.root, "old.handled")) || m.Status()[0].State != paused {
		t.Fatal("候选尚未停领，旧版已恢复")
	}
	markGuardFile(t, m, "permit")
	for _, old := range before {
		if got := waitState(t, m, old.Name, "running", 0); !got.Ready || got.PID != old.PID {
			t.Fatal("未按序恢复", got)
		}
	}
	if missing(filepath.Join(m.root, "old.handled")) {
		t.Fatal("停领确认后旧版未恢复工作")
	}
}

func TestDependencyPausesWholeChain(t *testing.T) {
	source := lifecycleSpec(t, "source", "transient")
	dependent := lifecycleSpec(t, "actor", "dependent")
	dependent.DependsOn = []string{source.Name}
	ext := helper(t, "external", "healthy")
	ext.DependsOn = []string{source.Name}
	m := runTestManager(t, source, dependent, ext)
	waitState(t, m, "actor", "running", 0)
	waitState(t, m, "external", "running", 0)
	initial := m.Status()
	path := func(name string) string { return filepath.Join(m.root, name) }
	if err := os.WriteFile(path("offline"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	limit := time.Now().Add(5 * time.Second)
	for (missing(path("dependent.paused")) || missing(path("transient.paused")) || m.Status()[2].Ready) && time.Now().Before(limit) {
		time.Sleep(receiptPoll)
	}
	if missing(path("dependent.paused")) || missing(path("transient.paused")) || m.Status()[2].Ready {
		t.Fatal("依赖失效后仍在领取", m.Status())
	}
	if err := os.WriteFile(path("dependent.pending"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(reportInterval + dependencyPoll)
	if !missing(path("dependent.handled")) {
		t.Fatal("暂停期间执行了工作")
	}
	if err := os.Remove(path("offline")); err != nil {
		t.Fatal(err)
	}
	limit = time.Now().Add(6 * time.Second)
	for (missing(path("dependent.handled")) || !m.Status()[1].Ready || !m.Status()[2].Ready) && time.Now().Before(limit) {
		time.Sleep(receiptPoll)
	}
	if missing(path("dependent.handled")) {
		t.Fatal("未恢复领取", m.Status())
	}
	for i, got := range m.Status() {
		if !got.Ready || got.PID != initial[i].PID {
			t.Fatal(got)
		}
	}
}
