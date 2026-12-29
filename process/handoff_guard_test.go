package process

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	guardTimeout  = 5 * reportInterval // 测试等待依赖变化的最长时间，覆盖多轮子进程回执。
	warmupTimeout = 2 * guardTimeout   // 候选延迟预热的最长时间，留出检验旧版状态的窗口。
)

func TestReleasePreservesLogicalRolesUntilExplicitReload(t *testing.T) {
	a, b := lifecycleSpec(t, "jobs:1", "ok"), lifecycleSpec(t, "jobs:2", "ok")
	a.Role, b.Role = "jobs", "jobs"
	m := runTestManager(t, a, b)
	waitState(t, m, a.Name, "running", 0)
	waitState(t, m, b.Name, "running", 0)
	var plan []Spec
	m.Upgrade = func(context.Context) ([]Spec, func(bool), error) { return plan, nil, nil }
	m.Rollback = m.Upgrade
	for _, action := range []string{"upgrade", "rollback"} {
		if err := m.Action(action, ""); err == nil || !strings.Contains(err.Error(), a.Role) || !strings.Contains(err.Error(), "reload") {
			t.Fatal("发布时未明确拒绝移除整个逻辑角色", action, err)
		}
		if got := m.Status(); len(got) != 2 || !got[0].Ready || !got[1].Ready {
			t.Fatal("拒绝发布时影响了原有实例", got)
		}
	}
	plan = []Spec{a}
	if err := m.Action("upgrade", ""); err != nil {
		t.Fatal("缩减同一角色的副本数被拒绝", err)
	}
	waitProcessCount(t, m, 1)
	m.Reload = func() ([]Spec, error) { return nil, nil }
	if err := m.Action("reload", ""); err != nil {
		t.Fatal("显式禁用被拒绝", err)
	}
	waitProcessCount(t, m, 0)
	plan = nil
	if err := m.Action("upgrade", ""); err == nil {
		t.Fatal("当前无托管实例时仍接受了空发布计划")
	}
}

// 已停领的实例会在后台完成退出。下一次交接仍须遵守并存代数上限。
func waitProcessCount(t *testing.T, m *Manager, want int) {
	t.Helper()
	deadline := time.Now().Add(guardTimeout)
	for len(m.Status()) != want && time.Now().Before(deadline) {
		time.Sleep(receiptPoll)
	}
	if got := m.Status(); len(got) != want {
		t.Fatal("未按计划移除旧进程", got)
	}
}

func markGuardFile(t *testing.T, m *Manager, name string) string {
	t.Helper()
	path := filepath.Join(m.root, name)
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func startHandoff(m *Manager, action string) <-chan error {
	done := make(chan error, 1)
	go func() { done <- m.Action(action, "") }()
	return done
}

func handoffResult(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(guardTimeout):
		t.Fatal("交接未及时返回")
		return nil
	}
}

func TestWarmupKeepsCheckingOldWorker(t *testing.T) {
	old := lifecycleSpec(t, "jobs", "transient")
	m := runTestManager(t, old)
	before := waitState(t, m, old.Name, "running", 0)
	next := lifecycleSpec(t, old.Name, "blocked")
	next.StopTimeout = warmupTimeout
	m.Reload = func() ([]Spec, error) { return []Spec{next}, nil }
	done := startHandoff(m, "reload")
	waitState(t, m, old.Name, "preparing", 0)
	offline := markGuardFile(t, m, "offline")
	pausedOld := waitState(t, m, old.Name, paused, 0)
	if pausedOld.PID != before.PID || pausedOld.Ready || missing(filepath.Join(m.root, "transient.paused")) {
		t.Fatal("预热期间旧版未按自身检查结果停领", m.Status())
	}
	markGuardFile(t, m, "transient.pending")
	time.Sleep(reportInterval + dependencyPoll)
	if !missing(filepath.Join(m.root, "transient.handled")) {
		t.Fatal("旧版暂停后仍领取了新任务")
	}
	markGuardFile(t, m, "release")
	if err := handoffResult(t, done); err == nil {
		t.Fatal("旧版已不再就绪，仍继续交接")
	}
	if err := os.Remove(offline); err != nil {
		t.Fatal(err)
	}
	if got := waitState(t, m, old.Name, "running", 0); got.PID != before.PID || !got.Ready {
		t.Fatal("旧版未原地恢复", got)
	}
}

func TestWarmupKeepsCheckingOldLiveness(t *testing.T) {
	var unhealthy atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if unhealthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	old := lifecycleSpec(t, "jobs", "ok")
	old.Health = Probe{Type: "http", Target: server.URL, Interval: dependencyPoll, Failures: 1}
	old.RestartLimit = 1
	m := runTestManager(t, old)
	waitState(t, m, old.Name, "running", 0)
	next := lifecycleSpec(t, old.Name, "blocked")
	next.StopTimeout = warmupTimeout
	m.Reload = func() ([]Spec, error) { return []Spec{next}, nil }
	done := startHandoff(m, "reload")
	waitState(t, m, old.Name, "preparing", 0)
	unhealthy.Store(true)
	waitState(t, m, old.Name, "cooldown", 0)
	markGuardFile(t, m, "release")
	if err := handoffResult(t, done); err == nil {
		t.Fatal("预热期间旧版已退出，仍按原来的就绪状态交接")
	}
}

func TestActivationRechecksNewDependency(t *testing.T) {
	source := lifecycleSpec(t, "source", "transient")
	old := lifecycleSpec(t, "jobs", "prior")
	m := runTestManager(t, source, old)
	waitState(t, m, source.Name, "running", 0)
	before := waitState(t, m, old.Name, "running", 0)
	next := lifecycleSpec(t, old.Name, "blocked")
	next.DependsOn, next.StopTimeout = []string{source.Name}, warmupTimeout
	m.Reload = func() ([]Spec, error) { return []Spec{source, next}, nil }
	done := startHandoff(m, "reload")
	waitState(t, m, old.Name, "preparing", 0)
	markGuardFile(t, m, "offline")
	waitState(t, m, source.Name, paused, 0)
	markGuardFile(t, m, "blocked.pending")
	markGuardFile(t, m, "release")
	if err := handoffResult(t, done); err == nil || !missing(filepath.Join(m.root, "blocked.handled")) {
		t.Fatal("激活前上游已暂停，候选仍获得了任务", err, m.Status())
	}
	if got := waitState(t, m, old.Name, "running", 0); got.PID != before.PID || !got.Ready {
		t.Fatal("无此依赖的旧版未继续服务", got)
	}
}

func TestObservationRejectsLostDependencyAndDefersRestore(t *testing.T) {
	source := lifecycleSpec(t, "source", "transient")
	old := lifecycleSpec(t, "jobs", "prior")
	old.DependsOn = []string{source.Name}
	m := runTestManager(t, source, old)
	before := waitState(t, m, old.Name, "running", 0)
	next := lifecycleSpec(t, old.Name, "dependent")
	next.DependsOn, next.Observation = old.DependsOn, guardTimeout
	committed := true
	m.Upgrade = func(context.Context) ([]Spec, func(bool), error) {
		return []Spec{source, next}, func(ok bool) { committed = ok }, nil
	}
	done := startHandoff(m, "upgrade")
	waitState(t, m, old.Name, "observing", 0)
	markGuardFile(t, m, "prior.pending")
	offline := markGuardFile(t, m, "offline")
	waitState(t, m, source.Name, paused, 0)
	if err := handoffResult(t, done); err == nil || committed {
		t.Fatal("未变更的上游已暂停，仍提交了升级", err, m.Status())
	}
	if missing(filepath.Join(m.root, "dependent.paused")) {
		t.Fatal("上游失效后候选未确认停领")
	}
	got := waitState(t, m, old.Name, paused, 0)
	if got.Ready || got.PID != before.PID || !missing(filepath.Join(m.root, "prior.handled")) {
		t.Fatal("依赖恢复前旧版提前领取了任务", got)
	}
	if err := os.Remove(offline); err != nil {
		t.Fatal(err)
	}
	if got = waitState(t, m, old.Name, "running", 0); !got.Ready || got.PID != before.PID || missing(filepath.Join(m.root, "prior.handled")) {
		t.Fatal("依赖恢复后未由旧版继续领取", got)
	}
}

func TestActivationRechecksPreparedDependency(t *testing.T) {
	source, jobs := lifecycleSpec(t, "source", "old"), lifecycleSpec(t, "jobs", "prior")
	jobs.DependsOn = []string{source.Name}
	m := runTestManager(t, source, jobs)
	before := waitState(t, m, jobs.Name, "running", 0)
	nextSource := lifecycleSpec(t, source.Name, "transient")
	nextJobs := lifecycleSpec(t, jobs.Name, "dependent")
	nextJobs.DependsOn = jobs.DependsOn
	markGuardFile(t, m, "dependent.pending")
	// 上游首次接管已成功。利用其外部探针等到第二轮 Check 失败，再放行下游接管。
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		for _, name := range []string{"offline", "transient.pending"} {
			if err := os.WriteFile(filepath.Join(m.root, name), nil, 0600); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
		}
		for missing(filepath.Join(m.root, "transient.handled")) && req.Context().Err() == nil {
			time.Sleep(receiptPoll)
		}
		time.Sleep(dependencyPoll)
	}))
	defer probe.Close()
	nextSource.Readiness = Probe{Type: "http", Target: probe.URL}
	m.Reload = func() ([]Spec, error) { return []Spec{nextSource, nextJobs}, nil }
	if err := m.Action("reload", ""); err == nil || !strings.Contains(err.Error(), "依赖") && !strings.Contains(err.Error(), "失去就绪状态") {
		t.Fatal("未在激活下游前发现同批上游失去就绪", err)
	}
	if !missing(filepath.Join(m.root, "dependent.handled")) {
		t.Fatal("同批上游不可用时仍激活了下游")
	}
	if got := waitState(t, m, jobs.Name, "running", 0); got.PID != before.PID || !got.Ready {
		t.Fatal("旧版下游未恢复", got)
	}
}

func TestRollbackReplacesBlockedChain(t *testing.T) {
	for _, state := range []string{"waiting", paused} {
		t.Run(state, func(t *testing.T) {
			var unhealthy atomic.Bool
			probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if unhealthy.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
				}
			}))
			defer probe.Close()
			source, jobs := lifecycleSpec(t, "source", "ok"), lifecycleSpec(t, "jobs", "prior")
			jobs.DependsOn = []string{source.Name}
			source.RestartLimit = 1
			if state == "waiting" {
				source.Env["ROLE"] = "crash"
			} else {
				source.Health = Probe{Type: "http", Target: probe.URL, Interval: dependencyPoll, Failures: 1}
			}
			m := runTestManager(t, source, jobs)
			if state == paused {
				waitState(t, m, jobs.Name, "running", 0)
				unhealthy.Store(true)
			}
			waitState(t, m, source.Name, "cooldown", 0)
			before := waitState(t, m, jobs.Name, state, 0)
			nextSource, nextJobs := lifecycleSpec(t, source.Name, "previous"), lifecycleSpec(t, jobs.Name, "dependent")
			nextJobs.DependsOn = jobs.DependsOn
			nextSource.Observation, nextJobs.Observation = dependencyPoll, dependencyPoll
			m.Rollback = func(context.Context) ([]Spec, func(bool), error) {
				return []Spec{nextSource, nextJobs}, nil, nil
			}
			if err := m.Action("rollback", ""); err != nil {
				t.Fatal("冷却中的上游和受阻的下游未能整组回滚", err)
			}
			waitProcessCount(t, m, 2)
			if got := m.Status(); !got[0].Ready || !got[1].Ready || got[1].PID == before.PID {
				t.Fatal("回滚后的进程组没有按序恢复", got)
			}
		})
	}
}

func TestRestoreKeepsSupervisingRecoveredUpstream(t *testing.T) {
	source, jobs := lifecycleSpec(t, "source", "transient"), lifecycleSpec(t, "jobs", "transient")
	jobs.Directory = t.TempDir()
	jobs.DependsOn = []string{source.Name}
	m := runTestManager(t, source, jobs)
	before := waitState(t, m, jobs.Name, "running", 0)
	nextSource, nextJobs := lifecycleSpec(t, source.Name, "new"), lifecycleSpec(t, jobs.Name, "brief")
	nextJobs.DependsOn = jobs.DependsOn
	m.Upgrade = func(context.Context) ([]Spec, func(bool), error) {
		return []Spec{nextSource, nextJobs}, nil, nil
	}
	done := startHandoff(m, "upgrade")
	waitState(t, m, jobs.Name, "observing", 0)
	blocked := filepath.Join(jobs.Directory, "offline")
	if err := os.WriteFile(blocked, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := handoffResult(t, done); err == nil {
		t.Fatal("短暂存活的候选被提交")
	}
	waitState(t, m, source.Name, "running", 0)
	offline := markGuardFile(t, m, "offline")
	waitState(t, m, source.Name, paused, 0)
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, jobs.Name, paused, 0)
	if err := os.Remove(offline); err != nil {
		t.Fatal(err)
	}
	if got := waitState(t, m, jobs.Name, "running", 0); got.PID != before.PID || !got.Ready {
		t.Fatal("下游未按原依赖恢复", got)
	}
}

func TestPauseFailureRemainsVisibleUntilAcknowledged(t *testing.T) {
	source, jobs := lifecycleSpec(t, "source", "transient"), lifecycleSpec(t, "jobs", "refuse")
	jobs.DependsOn = []string{source.Name}
	m := runTestManager(t, source, jobs)
	waitState(t, m, jobs.Name, "running", 0)
	markGuardFile(t, m, "offline")
	waitState(t, m, jobs.Name, "pause_failed", 0)
	time.Sleep(reportInterval / 2)
	if got := m.Status()[1]; got.State != "pause_failed" || got.Ready || got.Active == 0 {
		t.Fatal("尚未确认停领就覆盖了暂停失败状态", got)
	}
	markGuardFile(t, m, "permit")
	waitState(t, m, jobs.Name, paused, 0)
}

func TestRollbackClaimsExitedWorkerAcrossCooldown(t *testing.T) {
	old := lifecycleSpec(t, "jobs", "crash")
	old.RestartLimit, old.Cooldown = 1, reportInterval
	m := runTestManager(t, old)
	before := waitState(t, m, old.Name, "cooldown", 0)
	next := lifecycleSpec(t, old.Name, "blocked")
	next.BuildID, next.StopTimeout, next.Observation = "previous", warmupTimeout, dependencyPoll
	m.Rollback = func(context.Context) ([]Spec, func(bool), error) { return []Spec{next}, nil, nil }
	done := startHandoff(m, "rollback")
	waitState(t, m, old.Name, "preparing", 0)
	time.Sleep(time.Until(time.UnixMilli(*before.RetryAt)) + dependencyPoll)
	if got := m.Status()[0]; got.PID != 0 || got.Restarts != before.Restarts {
		t.Fatal("预热期间旧版抢先试启", got)
	}
	markGuardFile(t, m, "release")
	if err := handoffResult(t, done); err != nil {
		t.Fatal(err)
	}
	if got := m.Status(); len(got) != 1 || !got[0].Ready || got[0].BuildID != next.BuildID {
		t.Fatal("回滚未恢复已退出的实例", got)
	}
}

func TestRollbackPreservesManualStop(t *testing.T) {
	old := lifecycleSpec(t, "jobs", "crash")
	old.RestartLimit = 1
	m := runTestManager(t, old)
	waitState(t, m, old.Name, "cooldown", 0)
	next := lifecycleSpec(t, old.Name, "ok")
	next.Observation = dependencyPoll
	m.Rollback = func(context.Context) ([]Spec, func(bool), error) { return []Spec{next}, nil, nil }
	if err := m.Action("stop", old.Name); err != nil {
		t.Fatal(err)
	}
	if err := m.Action("rollback", ""); err == nil {
		t.Fatal("回滚覆盖了手动停止")
	}
	waitState(t, m, old.Name, "stopped", 0)
}

func TestFailedRollbackReleasesCooldown(t *testing.T) {
	old := lifecycleSpec(t, "jobs", "crash")
	old.RestartLimit, old.Cooldown = 1, reportInterval
	m := runTestManager(t, old)
	before := waitState(t, m, old.Name, "cooldown", 0)
	next := lifecycleSpec(t, old.Name, "fail-start")
	next.Observation = dependencyPoll
	m.Rollback = func(context.Context) ([]Spec, func(bool), error) { return []Spec{next}, nil, nil }
	if err := m.Action("rollback", ""); err == nil || !strings.Contains(err.Error(), "拒绝切换") {
		t.Fatal("回滚候选未进入接管检查", err)
	}
	got := waitState(t, m, old.Name, "cooldown", before.Restarts+1)
	if got.RetryAt == nil || *got.RetryAt <= *before.RetryAt || got.PID != 0 {
		t.Fatal("候选失败后旧版未按原策略试启并冷却", got)
	}
}

func TestRollbackRefusesLiveUnreadyWorker(t *testing.T) {
	old := lifecycleSpec(t, "jobs", "blocked")
	m := runTestManager(t, old)
	// 启动意图先于操作系统分配 PID，必须等到确有存活进程再发起回滚。
	deadline := time.Now().Add(guardTimeout)
	for m.Status()[0].PID == 0 && time.Now().Before(deadline) {
		time.Sleep(receiptPoll)
	}
	before := m.Status()[0]
	if before.PID == 0 || before.State != "starting" || before.Ready {
		t.Fatal("未进入进程已启动但尚未就绪的阶段", before)
	}
	next := lifecycleSpec(t, old.Name, "ok")
	next.Observation = dependencyPoll
	m.Rollback = func(context.Context) ([]Spec, func(bool), error) { return []Spec{next}, nil, nil }
	if err := m.Action("rollback", ""); err == nil {
		t.Fatal("未确认停领就替换了存活的旧版")
	}
	markGuardFile(t, m, "release")
	if got := waitState(t, m, old.Name, "running", 0); got.PID != before.PID || !got.Ready {
		t.Fatal("旧版未在原进程内恢复", before, got)
	}
}
