// Package process 使用一个独立的进程管理器托管多个服务。
package process

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"sync"
	"time"
)

const (
	dependencyPoll = 100 * time.Millisecond // 依赖就绪等待间隔。
	maxLogBytes    = 32 << 10               // 每个进程最多保留最近 32 KiB 标准输出及错误。
	jitterDivisor  = 5                      // 退避时最多扣除五分之一的随机等待时间。
)

type Status struct {
	Metrics
	Handoff     bool   `json:"handoff"`
	BuildID     string `json:"build_id,omitempty"`
	HeartbeatAt *int64 `json:"heartbeat_at,omitempty"`
	Name        string `json:"name"`
	State       string `json:"state"`
	PID         int    `json:"pid"`
	Ready       bool   `json:"ready"`
	Restarts    int    `json:"restarts"`
	RetryAt     *int64 `json:"retry_at,omitempty"`
	DrainAt     *int64 `json:"drain_at,omitempty"`
	StartedAt   *int64 `json:"started_at"`
	LastExit    string `json:"last_exit,omitempty"`
}

type role struct {
	generation   uint64
	current      *child
	reserved     bool
	spec         Spec
	state        Status
	actions      chan string
	drainRequest chan chan error
	stopped      chan struct{}
	drained      chan struct{}
	log          []byte
}

type Manager struct {
	Audit        func(action, name, result string) error
	RequireAudit bool
	generation   uint64
	Rollback     func(context.Context) ([]Spec, func(bool), error)
	Reload       func() ([]Spec, error)
	Upgrade      func(context.Context) ([]Spec, func(bool), error)
	run          context.Context
	retiring     []*role
	candidates   []*role
	retired      sync.WaitGroup
	recovering   bool
	transition   sync.Mutex
	root         string
	out          io.Writer
	mu           sync.Mutex
	logging      sync.Mutex
	roles        []*role
	byName       map[string]*role
	started      bool
	done         chan struct{}
	cancel       context.CancelFunc
}

func NewManager(root string, list []Spec, out io.Writer) (*Manager, error) {
	plan, err := Plan(root, list)
	if err != nil {
		return nil, err
	}
	if len(plan) == 0 {
		return nil, errors.New("没有可托管的进程")
	}
	if out == nil {
		out = io.Discard
	}
	m := &Manager{root: root, out: out, byName: map[string]*role{}, done: make(chan struct{})}
	for _, s := range plan {
		r := newRole(s)
		m.roles = append(m.roles, r)
		m.byName[s.Name] = r
	}
	return m, nil
}

func (m *Manager) Status() []Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]Status, 0, len(m.roles))
	all := append(append([]*role(nil), m.roles...), m.retiring...)
	for _, r := range append(all, m.candidates...) {
		s := r.state
		s.RetryAt = copyStamp(s.RetryAt)
		s.DrainAt = copyStamp(s.DrainAt)
		s.HeartbeatAt = copyStamp(s.HeartbeatAt)
		s.LastFinishedAt = copyStamp(s.LastFinishedAt)
		if s.StartedAt != nil {
			stamp := *s.StartedAt
			s.StartedAt = &stamp
		}
		result = append(result, s)
	}
	return result
}

type roleWriter struct {
	m *Manager
	r *role
}

func (w roleWriter) Write(p []byte) (int, error) {
	w.m.logging.Lock()
	defer w.m.logging.Unlock()
	w.r.log = append(w.r.log, p...)
	if len(w.r.log) > maxLogBytes {
		w.r.log = append([]byte(nil), w.r.log[len(w.r.log)-maxLogBytes:]...)
	}
	_, err := fmt.Fprintf(w.m.out, "[%s] %s", w.r.spec.Name, p)
	return len(p), err
}
func (m *Manager) Logs(name string) (string, error) {
	m.mu.Lock()
	r := m.byName[name]
	m.mu.Unlock()
	m.logging.Lock()
	defer m.logging.Unlock()
	if r == nil {
		return "", errors.New("未找到进程")
	}
	return string(r.log), nil
}

func (m *Manager) audit(action, name, result string) error {
	if m.Audit == nil {
		if m.RequireAudit {
			return errors.New("未配置管理审计")
		}
		return nil
	}
	if err := m.Audit(action, name, result); err != nil {
		m.logging.Lock()
		fmt.Fprintln(m.out, "进程管理审计写入失败", action, result)
		m.logging.Unlock()
		if m.RequireAudit {
			return errors.New("进程管理审计写入失败")
		}
	}
	return nil
}

func (m *Manager) Action(action, name string) (err error) {
	if !namePattern.MatchString(action) || name != "" && !namePattern.MatchString(name) {
		return errors.New("无效进程操作或名称")
	}
	if e := m.audit(action, name, "requested"); e != nil && !(action == "stop" && name == "") {
		return e
	}
	defer func() {
		result := "accepted"
		if err != nil {
			result = "failed"
		}
		if e := m.audit(action, name, result); e != nil && err == nil && !(action == "stop" && name == "") {
			err = errors.New("操作已受理，但结果审计失败，请核对状态后再操作")
		}
	}()
	return m.execute(action, name)
}

func (m *Manager) execute(action, name string) error {
	if name == "" && action == "stop" {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.cancel == nil {
			return errors.New("管理器尚未启动")
		}
		m.cancel()
		return nil
	}
	if !m.transition.TryLock() {
		return errors.New("管理器正在切换进程，请稍后重试")
	}
	defer m.transition.Unlock()
	m.mu.Lock()
	r := m.byName[name]
	recovering := m.recovering && (name == "" || r != nil && r.reserved)
	running := m.cancel != nil
	m.mu.Unlock()
	if recovering {
		return errors.New("候选进程尚未停领或旧版本仍在恢复，禁止并行调整")
	}
	if (action == "reload" || action == "upgrade" || action == "rollback") && name == "" {
		return m.reload(action)
	}
	if action != "start" && action != "stop" && action != "restart" && action != "drain" {
		return errors.New("无效进程操作")
	}
	if !running {
		return errors.New("管理器尚未启动")
	}
	if r == nil {
		return fmt.Errorf("未找到进程 %q", name)
	}
	m.mu.Lock()
	ready, state, current := r.state.Ready, r.state.State, r.current
	m.mu.Unlock()
	if action == "drain" && (state == draining || state == "stopped") {
		return nil
	}
	if state == draining {
		return errors.New("进程正在排空，请等待完成")
	}
	if action == "drain" {
		if current == nil || (!ready && state != paused) || !r.spec.Drain && !r.spec.Handoff {
			return errors.New("进程未就绪或不支持排空")
		}
		ack := make(chan error, 1)
		select {
		case r.drainRequest <- ack:
			return <-ack
		case <-current.exited:
			return errors.New("进程已退出")
		case <-m.run.Done():
			return m.run.Err()
		}
	}
	select {
	case r.actions <- action:
		// 受理停机后，下一次交接不能再把该实例当作可试启的冷却进程。
		if action == "stop" {
			m.mu.Lock()
			if r.state.State != "stopped" {
				r.setLocked("stopping", r.state.PID, false)
			}
			m.mu.Unlock()
		}
		return nil
	case <-m.done:
		return errors.New("管理器已关闭")
	case <-r.stopped:
		return errors.New("进程已退出管理")
	}
}

// Run 的父上下文取消后先停止依赖方，确保被依赖进程在排空期间仍能提供服务。
func (m *Manager) Run(ctx context.Context) error {
	m.transition.Lock()
	m.mu.Lock()
	if m.started || ctx == nil {
		m.mu.Unlock()
		m.transition.Unlock()
		return errors.New("管理器只能运行一次且需要上下文")
	}
	m.started = true
	run, cancel := context.WithCancel(ctx)
	m.run = run
	m.cancel = cancel
	m.mu.Unlock()
	defer cancel()
	defer close(m.done)
	closeControl, err := m.listen()
	if err != nil {
		m.mu.Lock()
		m.cancel = nil
		m.mu.Unlock()
		m.transition.Unlock()
		return err
	}
	defer closeControl()
	if err := m.audit("start", "", "requested"); err != nil {
		m.mu.Lock()
		m.cancel = nil
		m.mu.Unlock()
		m.transition.Unlock()
		return err
	}
	for _, r := range m.roles {
		go m.supervise(r, nil)
	}
	m.transition.Unlock()
	<-run.Done()
	m.transition.Lock()
	defer m.transition.Unlock()
	m.mu.Lock()
	m.cancel = nil
	retiring := append([]*role(nil), m.retiring...)
	m.mu.Unlock()
	stopRoles(m.roles, retiring)
	m.retired.Wait()
	return nil
}

// 同层的进程并发退出，只有其全部依赖方停止后，才关闭被依赖进程。
func stopRoles(roles, retiring []*role) {
	dependents := map[string][]<-chan struct{}{}
	// 只延迟旧任务仍在使用的依赖。新实例和无关服务应立即停止领取。
	for _, r := range retiring {
		for _, name := range r.spec.DependsOn {
			dependents[name] = append(dependents[name], r.drained)
		}
	}
	var wg sync.WaitGroup
	for i := len(roles) - 1; i >= 0; i-- {
		r := roles[i]
		for _, dep := range r.spec.DependsOn {
			dependents[dep] = append(dependents[dep], r.stopped)
		}
		wait := dependents[r.spec.Name]
		wg.Go(func() {
			for _, done := range wait {
				<-done
			}
			r.send("shutdown")
			<-r.stopped
		})
	}
	wg.Wait()
}

func (r *role) send(action string) {
	select {
	case r.actions <- action:
	case <-r.stopped:
	}
}

func newRole(s Spec) *role {
	return &role{spec: s, state: Status{Name: s.Name, State: "waiting", BuildID: s.BuildID, Handoff: s.Handoff}, actions: make(chan string), stopped: make(chan struct{}), drainRequest: make(chan chan error)}
}

func copyStamp(t *int64) *int64 {
	if t == nil {
		return nil
	}
	n := *t
	return &n
}

// 调用方持有管理器锁。交接时同批上游由候选回执确认，其余上游始终看实时就绪状态。
func (r *role) blockedBy(roles map[string]*role, prepared map[*role]*child) string {
	for _, name := range r.spec.DependsOn {
		dep := roles[name]
		if dep == nil {
			return name
		}
		p := prepared[dep]
		if p == nil {
			if !dep.state.Ready {
				return name
			}
			p = dep.current
		}
		if p == nil || p.finished() {
			return name
		}
	}
	return ""
}

func (m *Manager) canStartLocked(r *role) bool {
	return m.run.Err() == nil && !r.reserved && m.byName[r.spec.Name] == r && r.blockedBy(m.byName, nil) == ""
}

func (m *Manager) set(r *role, state string, pid int, ready bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r.setLocked(state, pid, ready)
}

func (r *role) setLocked(state string, pid int, ready bool) {
	if state != "cooldown" {
		r.state.RetryAt = nil
	}
	if state != draining {
		r.state.DrainAt = nil
	} else if r.state.DrainAt == nil {
		now := time.Now().UnixMilli()
		r.state.DrainAt = &now
	}
	if pid == 0 {
		r.state.Active = 0
	}
	if pid != 0 && r.state.PID != pid {
		now := time.Now().UnixMilli()
		if r.state.StartedAt != nil {
			r.state.Restarts++
		}
		r.state.StartedAt = &now
		r.state.HeartbeatAt = nil
		r.state.Metrics = Metrics{}
	}
	r.state.State, r.state.PID, r.state.Ready = state, pid, ready
}

func delay(previous time.Duration, s Spec) time.Duration {
	if previous == 0 {
		return s.RestartDelay
	}
	if previous > s.MaxDelay/2 {
		return s.MaxDelay
	}
	return previous * 2
}

func (m *Manager) supervise(r *role, prepared *child) {
	defer close(r.stopped)
	log := roleWriter{m, r}
	var wait time.Duration
	var budget restartBudget
	var retry time.Time
	enabled := true
	for {
		p := prepared
		activated := p != nil
		prepared = nil
		var err error
		if p == nil {
			var wake <-chan time.Time
			m.mu.Lock()
			switch {
			case !enabled:
				r.setLocked("stopped", 0, false)
			case !retry.IsZero():
				r.setLocked("cooldown", 0, false)
				at := retry.UnixMilli()
				r.state.RetryAt = &at
				wake = time.After(time.Until(retry))
			case wait > 0:
				r.setLocked("backoff", 0, false)
				// #nosec G404 -- 随机数仅用于重启退避抖动，不生成安全凭证。
				wake = time.After(wait - time.Duration(rand.Int64N(int64(wait)/jitterDivisor+1)))
			case !m.canStartLocked(r):
				r.setLocked("waiting", 0, false)
				wake = time.After(dependencyPoll)
			default:
				wake = time.After(0)
			}
			m.mu.Unlock()
			select {
			case action := <-r.actions:
				if action == "shutdown" || action == "retire" {
					m.set(r, "stopped", 0, false)
					return
				}
				enabled, wait = action != "stop" && action != "drain", 0
				retry, budget = time.Time{}, restartBudget{}
				continue
			case <-wake:
				retry = time.Time{}
			}
			// 试启与回滚争用同一把锁，避免在检查通过和启动之间被另一方抢占。
			m.mu.Lock()
			if !m.canStartLocked(r) {
				m.mu.Unlock()
				wait = 0
				continue
			}
			r.setLocked("starting", 0, false)
			m.mu.Unlock()
			p, err = start(r.spec, log)
		}
		startAt := time.Now()
		if err == nil {
			m.mu.Lock()
			r.current = p
			m.mu.Unlock()
			fmt.Fprintf(log, "进程已启动 pid=%d\n", p.cmd.Process.Pid)
			var action string
			action, err = m.monitor(r, p, activated)
			m.mu.Lock()
			r.current = nil
			r.state.Ready = false
			m.mu.Unlock()
			if action == "retire" {
				return
			}
			if action == "drain" {
				if err := m.waitDrain(r, p); err != nil {
					fmt.Fprintf(log, "排空进程退出异常: %v\n", err)
				}
				enabled, wait = false, 0
				continue
			}
			if action != "" {
				m.set(r, "stopping", p.cmd.Process.Pid, false)
				p.stop()
				m.set(r, "stopped", 0, false)
				if action == "shutdown" {
					return
				}
				if action != "unhealthy" {
					budget = restartBudget{}
					enabled, wait = action == "restart", 0
					continue
				}
			}
		}
		reason := "正常退出"
		if err != nil {
			reason = err.Error()
		}
		m.mu.Lock()
		r.state.LastExit = reason
		m.mu.Unlock()
		fmt.Fprintf(log, "进程结束: %s\n", reason)
		enabled = r.spec.Restart == Always || r.spec.Restart == OnFailure && err != nil
		if time.Since(startAt) >= stableWindow {
			wait = 0
		}
		wait = delay(wait, r.spec)
		if enabled && budget.exhausted(r.spec, startAt, time.Now()) {
			retry = time.Now().Add(r.spec.Cooldown)
			wait = 0
			fmt.Fprintf(log, "重启熔断，%s 后试启\n", r.spec.Cooldown)
		}
	}
}

// 依赖不可用时暂停协作实例，外部服务仅告警；持续存活检查失败才重启。
func (m *Manager) monitor(r *role, p *child, activated bool) (string, error) {
	s := p.spec
	pid := p.cmd.Process.Pid
	live := time.NewTicker(s.Health.Interval)
	defer live.Stop()
	interval := s.Readiness.Interval
	if s.Handoff || len(s.DependsOn) > 0 {
		interval = min(interval, dependencyPoll)
	}
	readiness := time.NewTicker(interval)
	defer readiness.Stop()
	failures := 0
	started := time.Now()
	var probeAt, retryAt time.Time
	var probeReady, alerted bool
	checkReady := func() {
		m.mu.Lock()
		reserved := r.reserved
		m.mu.Unlock()
		if reserved || m.run.Err() != nil {
			return
		}
		if (!s.Handoff || activated) && !time.Now().Before(probeAt) {
			probeReady = s.Readiness.check(m.run) == nil
			probeAt = time.Now().Add(s.Readiness.Interval)
		}
		if !s.Handoff {
			m.mu.Lock()
			available := probeReady && m.canStartLocked(r)
			r.setLocked("running", pid, available)
			m.mu.Unlock()
			if !available && !alerted {
				fmt.Fprintln(roleWriter{m, r}, "依赖或就绪检查失败，进程不支持暂停，仅标记未就绪")
			}
			alerted = !available
			return
		}
		report, fresh := p.latest()
		// 探测期间可能已进入交接。归属检查、状态更新和撤销就绪必须在同一把锁内。
		m.mu.Lock()
		if r.reserved || m.run.Err() != nil {
			m.mu.Unlock()
			return
		}
		if !fresh {
			if r.state.State != "pause_failed" {
				r.setLocked("starting", pid, false)
			}
			m.mu.Unlock()
			return
		}
		// 自身的监听探针可能依赖激活。只有上游依赖和 Worker 的 Check 决定是否允许领取。
		available := report.Available && r.blockedBy(m.byName, nil) == ""
		if !activated {
			r.setLocked("starting", pid, false)
			m.mu.Unlock()
			if report.Phase == standby && available {
				activated = p.send(active) == nil
			}
			return
		}
		r.updateMetricsLocked(report)
		switch {
		case report.Phase == active && available:
			r.setLocked("running", pid, probeReady)
			m.mu.Unlock()
			alerted = false
			return
		case report.Phase == paused && !available:
			r.setLocked(paused, pid, false)
			m.mu.Unlock()
			return
		case report.Phase == standby:
			m.mu.Unlock()
			return
		}
		// 恢复前先撤销暂停状态，避免回滚同时接管。停领失败则保留告警直到收到确认。
		if r.state.State != "pause_failed" || available {
			r.setLocked("unavailable", pid, false)
		}
		m.mu.Unlock()
		if !alerted {
			fmt.Fprintln(roleWriter{m, r}, "依赖不可用，暂停领取，等待恢复")
			alerted = true
		}
		if time.Now().Before(retryAt) {
			return
		}
		phase := paused
		if available {
			phase = active
		}
		if report.Phase != phase {
			if err := p.change(m.run, phase); err != nil {
				retryAt = time.Now().Add(reportInterval)
				fmt.Fprintf(roleWriter{m, r}, "切换失败: %v\n", err)
				if phase == paused {
					m.set(r, "pause_failed", pid, false)
				}
				return
			}
		}
		if phase == paused {
			m.refreshMetrics(r, p)
			m.set(r, paused, pid, false)
		}
	}

	checkReady()
	for {
		select {
		case <-p.done:
			return "", p.result
		case ack := <-r.drainRequest:
			if s.Handoff {
				if err := p.change(m.run, paused); err != nil {
					ack <- errors.Join(err, p.change(m.run, active))
					continue
				}
			}
			if err := p.send(draining); err != nil {
				ack <- err
				continue
			}
			m.set(r, draining, pid, false)
			ack <- nil
			return "drain", nil
		case action := <-r.actions:
			if action != "start" {
				return action, nil
			}
		case <-readiness.C:
			checkReady()
		case <-live.C:
			m.mu.Lock()
			reserved := r.reserved
			m.mu.Unlock()
			if reserved {
				continue
			}
			err := s.Health.check(context.Background())
			if s.Handoff {
				report, fresh := p.latest()
				if !fresh && time.Since(started) > reportExpiry || fresh && !report.Healthy || report.FailedTransition && report.Phase == standby {
					err = errors.New("进程未响应或接管失败")
				}
			}
			if err != nil {
				failures++
				if failures >= s.Health.Failures {
					// 只允许监控或交接中的一方处置旧进程。
					m.mu.Lock()
					reserved = r.reserved
					if !reserved {
						r.state.Ready = false
					}
					m.mu.Unlock()
					if !reserved {
						return "unhealthy", err
					}
				}
			} else {
				failures = 0
			}
		}
	}
}
