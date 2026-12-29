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
	StartedAt   *int64 `json:"started_at"`
	LastExit    string `json:"last_exit,omitempty"`
}

type role struct {
	current  *child
	reserved bool
	spec     Spec
	state    Status
	actions  chan string
	stopped  chan struct{}
	drained  chan struct{}
	log      []byte
}

type Manager struct {
	Reload     func() ([]Spec, error)
	Upgrade    func(context.Context) ([]Spec, func(bool), error)
	run        context.Context
	retiring   []*role
	retired    sync.WaitGroup
	transition sync.Mutex
	root       string
	out        io.Writer
	mu         sync.Mutex
	logging    sync.Mutex
	roles      []*role
	byName     map[string]*role
	started    bool
	done       chan struct{}
	cancel     context.CancelFunc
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
	for _, r := range append(append([]*role(nil), m.roles...), m.retiring...) {
		s := r.state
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

func (m *Manager) Action(action, name string) error {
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
	if (action == "reload" || action == "upgrade") && name == "" {
		return m.reload(action)
	}
	if action != "start" && action != "stop" && action != "restart" && action != "drain" {
		return errors.New("无效进程操作")
	}
	m.mu.Lock()
	cancel := m.cancel
	m.mu.Unlock()
	if cancel == nil {
		return errors.New("管理器尚未启动")
	}
	r := m.byName[name]
	if r == nil {
		return fmt.Errorf("未找到进程 %q", name)
	}
	m.mu.Lock()
	ready, busy := r.state.Ready, r.state.State == draining
	m.mu.Unlock()
	if busy {
		return errors.New("进程正在排空，请等待完成")
	}
	if action == "drain" && (!ready || !r.spec.Drain && !r.spec.Handoff) {
		return errors.New("进程未就绪或不支持排空")
	}
	select {
	case r.actions <- action:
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
	return &role{spec: s, state: Status{Name: s.Name, State: "waiting", BuildID: s.BuildID, Handoff: s.Handoff}, actions: make(chan string), stopped: make(chan struct{})}
}

func copyStamp(t *int64) *int64 {
	if t == nil {
		return nil
	}
	n := *t
	return &n
}

func (m *Manager) ready(r *role) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.run.Err() != nil || r.reserved || m.byName[r.spec.Name] != r {
		return false
	}
	for _, dep := range r.spec.DependsOn {
		if m.byName[dep] == nil || !m.byName[dep].state.Ready {
			return false
		}
	}
	return true
}

func (m *Manager) set(r *role, state string, pid int, ready bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r.setLocked(state, pid, ready)
}

func (r *role) setLocked(state string, pid int, ready bool) {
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
	enabled := true
	for {
		p := prepared
		activated := p != nil
		prepared = nil
		var err error
		if p == nil {
			var wake <-chan time.Time
			switch {
			case !enabled:
				m.set(r, "stopped", 0, false)
			case wait > 0:
				m.set(r, "backoff", 0, false)
				wake = time.After(wait - time.Duration(rand.Int64N(int64(wait)/jitterDivisor+1)))
			case !m.ready(r):
				m.set(r, "waiting", 0, false)
				wake = time.After(dependencyPoll)
			default:
				wake = time.After(0)
			}
			select {
			case action := <-r.actions:
				if action == "shutdown" || action == "retire" {
					m.set(r, "stopped", 0, false)
					return
				}
				enabled, wait = action != "stop" && action != "drain", 0
				continue
			case <-wake:
			}
			if !m.ready(r) {
				wait = 0
				continue
			}
			m.set(r, "starting", 0, false)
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
				m.set(r, draining, p.cmd.Process.Pid, false)
				if err := p.send(draining); err != nil {
					fmt.Fprintf(log, "发送排空通知失败: %v\n", err)
				}
				if err := <-p.done; err != nil {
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
	}
}

// 就绪失败仅阻塞尚未启动的依赖方。只有存活检查持续失败才触发重启。
func (m *Manager) monitor(r *role, p *child, activated bool) (string, error) {
	s := p.spec
	pid := p.cmd.Process.Pid
	live := time.NewTicker(s.Health.Interval)
	defer live.Stop()
	interval := s.Readiness.Interval
	if s.Handoff {
		interval = min(interval, dependencyPoll)
	}
	readiness := time.NewTicker(interval)
	defer readiness.Stop()
	failures := 0
	started := time.Now()
	var probeAt time.Time
	var ready bool
	checkReady := func() {
		if !s.Handoff {
			m.set(r, "running", pid, s.Readiness.check(context.Background()) == nil)
			return
		}
		m.mu.Lock()
		reserved := r.reserved
		m.mu.Unlock()
		if reserved {
			return
		}
		report, fresh := p.latest()
		if !activated && fresh && report.Phase == standby && report.Ready {
			activated = true
			_ = p.send(active)
		}
		if !fresh || report.Phase != active {
			m.set(r, "starting", pid, false)
			return
		}
		if report.Ready && !time.Now().Before(probeAt) {
			ready = s.Readiness.check(context.Background()) == nil
			probeAt = time.Now().Add(s.Readiness.Interval)
		}
		m.record(r, p, report, report.Ready && ready)
	}
	checkReady()
	for {
		select {
		case err := <-p.done:
			return "", err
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
					return "unhealthy", err
				}
			} else {
				failures = 0
			}
		}
	}
}
