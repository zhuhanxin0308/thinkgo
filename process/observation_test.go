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
	activationProbe  = 1 // 仅配置就绪探针时，接管是第一次探测。
	observationProbe = 3 // 配置双探针时，预热和接管后第三次探测进入观察。
)

func TestObservationDetectsDependencyLossDuringProbes(t *testing.T) {
	t.Run("activation", func(t *testing.T) { checkProbeInterruption(t, activationProbe) })
	t.Run("observation", func(t *testing.T) { checkProbeInterruption(t, observationProbe) })
}

func checkProbeInterruption(t *testing.T, first int32) {
	t.Helper()
	source, old := lifecycleSpec(t, "source", "transient"), lifecycleSpec(t, "jobs", "prior")
	old.DependsOn = []string{source.Name}
	m := runTestManager(t, source, old)
	before := waitState(t, m, old.Name, "running", 0)

	// 两个探针相继覆盖上游停领、恢复，避免单次探测超时导致交接失败。
	var checks atomic.Int32
	entered, stopped, recovered := make(chan struct{}), make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		var release <-chan struct{}
		switch checks.Add(1) {
		case first:
			close(entered)
			release = stopped
		case first + 1:
			release = recovered
		default:
			return
		}
		select {
		case <-release:
		case <-req.Context().Done():
		}
	}))
	defer server.Close()
	const window = 3 * reportInterval // 测试观察窗口，覆盖上游失效和恢复的两轮回执。
	next := lifecycleSpec(t, old.Name, "dependent")
	next.DependsOn, next.Observation = old.DependsOn, window
	next.Readiness = Probe{Type: "http", Target: server.URL, Interval: guardTimeout}
	if first == observationProbe {
		next.Health = next.Readiness
	}
	specs := []Spec{source, next}
	if first == activationProbe {
		// 先接管的候选在其他实例接管期间也要持续检查依赖。
		other := lifecycleSpec(t, "other", "ok")
		other.Readiness, other.Observation = next.Readiness, window
		specs = append(specs, other)
	}
	committed := true
	m.Upgrade = func(context.Context) ([]Spec, func(bool), error) {
		return specs, func(ok bool) { committed = ok }, nil
	}
	done := startHandoff(m, "upgrade")
	select {
	case <-entered:
	case err := <-done:
		t.Fatal("指定探测开始前交接已结束", err)
	case <-time.After(guardTimeout):
		t.Fatal("未进入指定探测")
	}
	offline := markGuardFile(t, m, "offline")
	waitState(t, m, source.Name, paused, 0)
	markGuardFile(t, m, "dependent.pending")
	if err := os.Remove(offline); err != nil {
		t.Fatal(err)
	}
	close(stopped)
	waitState(t, m, source.Name, "running", 0)
	close(recovered)
	if err := handoffResult(t, done); err == nil || committed || !strings.Contains(err.Error(), "依赖") {
		t.Error("上游停领后未按依赖故障撤销交接", err, committed)
	}
	if !missing(filepath.Join(m.root, "dependent.handled")) {
		t.Fatal("外部探测阻塞期间候选仍领取了任务")
	}
	if got := waitState(t, m, old.Name, "running", 0); got.PID != before.PID || !got.Ready {
		t.Fatal("上游恢复后未由原实例继续服务", got)
	}
}

func TestObservationPausesAllReplicasBeforeWaitingForDrain(t *testing.T) {
	source, old := lifecycleSpec(t, "source", "transient"), lifecycleSpec(t, "jobs:1", "prior")
	old.Role, old.DependsOn = "jobs", []string{source.Name}
	m := runTestManager(t, source, old)
	defer markGuardFile(t, m, "finish")
	waitState(t, m, old.Name, "running", 0)
	next := []Spec{source}
	// 后三个副本都有在途任务，若逐个等待排空，第一个副本会错过停领。
	for _, name := range []string{old.Name, "jobs:2", "jobs:3", "jobs:4"} {
		mode := "long"
		if name == old.Name {
			mode = "dependent"
		}
		s := lifecycleSpec(t, name, mode)
		s.Role, s.DependsOn, s.Observation = old.Role, old.DependsOn, guardTimeout
		next = append(next, s)
	}
	m.Upgrade = func(context.Context) ([]Spec, func(bool), error) { return next, nil, nil }
	done := startHandoff(m, "upgrade")
	waitState(t, m, "jobs:4", "observing", 0)
	markGuardFile(t, m, "offline")
	waitState(t, m, source.Name, paused, 0)
	waitState(t, m, "jobs:4", draining, 0)
	markGuardFile(t, m, "dependent.pending")
	if err := handoffResult(t, done); err == nil || !strings.Contains(err.Error(), "依赖") {
		t.Fatal("上游停领后未按依赖故障撤销交接", err)
	}
	if missing(filepath.Join(m.root, "dependent.paused")) || !missing(filepath.Join(m.root, "dependent.handled")) {
		t.Fatal("等待其他副本排空期间，第一个副本仍在领取任务", m.Status())
	}
}
