// Package process 使用一个独立的进程管理器托管多个服务。
package process

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"reflect"
	"sync"
	"time"
)

const (
	dependencyPoll = 100 * time.Millisecond // 依赖就绪等待间隔。
	maxLogBytes    = 32 << 10               // 每个进程最多保留最近 32 KiB 标准输出及错误。
	jitterDivisor  = 5                      // 退避时最多扣除五分之一的随机等待时间。
)

type Status struct {
	Name      string `json:"name"`
	State     string `json:"state"`
	PID       int    `json:"pid"`
	Ready     bool   `json:"ready"`
	Restarts  int    `json:"restarts"`
	StartedAt *int64 `json:"started_at"`
	LastExit  string `json:"last_exit,omitempty"`
}

type role struct {
	spec    Spec
	state   Status
	actions chan string
	stopped chan struct{}
	log     []byte
}

type Manager struct {
	Reload     func() ([]Spec, error)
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
		r := &role{spec: s, state: Status{Name: s.Name, State: "waiting"}, actions: make(chan string), stopped: make(chan struct{})}
		m.roles = append(m.roles, r)
		m.byName[s.Name] = r
	}
	return m, nil
}

func (m *Manager) Status() []Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]Status, 0, len(m.roles))
	for _, r := range m.roles {
		s := r.state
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
	m.transition.Lock()
	defer m.transition.Unlock()
	if action == "reload" && name == "" && m.Reload != nil {
		return m.reload()
	}
	if action != "start" && action != "stop" && action != "restart" {
		return errors.New("无效进程操作")
	}
	m.mu.Lock()
	cancel := m.cancel
	m.mu.Unlock()
	if cancel == nil {
		return errors.New("管理器尚未启动")
	}
	if name == "" && action == "stop" {
		cancel()
		return nil
	}
	r := m.byName[name]
	if r == nil {
		return fmt.Errorf("未找到进程 %q", name)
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
		go m.supervise(r)
	}
	m.transition.Unlock()
	<-run.Done()
	m.transition.Lock()
	defer m.transition.Unlock()
	m.mu.Lock()
	m.cancel = nil
	m.mu.Unlock()
	stopRoles(m.roles, nil)
	return nil
}

func stopRoles(roles []*role, keep map[string]*role) {
	for i := len(roles) - 1; i >= 0; i-- {
		r := roles[i]
		if keep[r.spec.Name] == r {
			continue
		}
		select {
		case r.actions <- "shutdown":
		case <-r.stopped:
		}
		<-r.stopped
	}
}

// reload 在触碰现有子进程前校验完整新计划，只替换声明发生变化的实例。
func (m *Manager) reload() error {
	if m.cancel == nil {
		return errors.New("管理器未运行")
	}
	next, err := m.Reload()
	if err != nil {
		return err
	}
	newPlan, err := NewManager(m.root, next, m.out)
	if err != nil {
		return err
	}
	var launch []*role
	for i, r := range newPlan.roles {
		if old := m.byName[r.spec.Name]; old != nil && reflect.DeepEqual(old.spec, r.spec) {
			newPlan.roles[i] = old
			newPlan.byName[r.spec.Name] = old
		} else {
			launch = append(launch, r)
		}
	}
	stopRoles(m.roles, newPlan.byName)
	m.mu.Lock()
	m.roles, m.byName = newPlan.roles, newPlan.byName
	m.mu.Unlock()
	for _, r := range launch {
		go m.supervise(r)
	}
	return nil
}

func (m *Manager) ready(r *role) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, dep := range r.spec.DependsOn {
		if !m.byName[dep].state.Ready {
			return false
		}
	}
	return true
}

func (m *Manager) set(r *role, state string, pid int, ready bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if pid != 0 && r.state.PID != pid {
		now := time.Now().UnixMilli()
		if r.state.StartedAt != nil {
			r.state.Restarts++
		}
		r.state.StartedAt = &now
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

func (m *Manager) supervise(r *role) {
	defer close(r.stopped)
	log := roleWriter{m, r}
	var wait time.Duration
	enabled := true
	for {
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
			if action == "shutdown" {
				m.set(r, "stopped", 0, false)
				return
			}
			enabled, wait = action != "stop", 0
			continue
		case <-wake:
		}
		if !m.ready(r) {
			wait = 0
			continue
		}
		m.set(r, "starting", 0, false)
		startAt := time.Now()
		p, err := start(r.spec, log)
		if err == nil {
			fmt.Fprintf(log, "进程已启动 pid=%d\n", p.cmd.Process.Pid)
			var action string
			action, err = m.monitor(r, p)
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
func (m *Manager) monitor(r *role, p *child) (string, error) {
	s := p.spec
	pid := p.cmd.Process.Pid
	live := time.NewTicker(s.Health.Interval)
	defer live.Stop()
	readiness := time.NewTicker(s.Readiness.Interval)
	defer readiness.Stop()
	failures := 0
	checkReady := func() { m.set(r, "running", pid, s.Readiness.check(context.Background()) == nil) }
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
			if err := s.Health.check(context.Background()); err != nil {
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
