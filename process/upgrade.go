package process

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"
)

const quickDrain = 500 * time.Millisecond // 短任务在返回管理结果前可完成退出，慢任务改为后台排空。

func (m *Manager) record(r *role, p *child, report receipt, ready bool) {
	m.mu.Lock()
	r.setLocked("running", p.cmd.Process.Pid, ready)
	r.state.Metrics = report.Metrics
	r.state.HeartbeatAt = &report.At
	m.mu.Unlock()
}

// reload 先校验完整计划，再预热所有候选进程，最后暂停旧版并逐个激活。
// 管理器只负责交接协议，任务去重和数据库变更仍由相应适配器负责。
func (m *Manager) reload(action string) (err error) {
	if m.cancel == nil || m.run.Err() != nil {
		return errors.New("管理器未运行")
	}
	var specs []Spec
	switch {
	case action == "reload" && m.Reload != nil:
		specs, err = m.Reload()
	case action == "upgrade" && m.Upgrade != nil || action == "rollback" && m.Rollback != nil:
		var finish func(bool)
		prepare := m.Upgrade
		if action == "rollback" {
			prepare = m.Rollback
		}
		specs, finish, err = prepare(m.run)
		if finish != nil {
			defer func() { finish(err == nil) }()
		}
	default:
		return errors.New("当前入口未配置此操作")
	}
	if err != nil {
		return err
	}
	plan, err := Plan(m.root, specs)
	if err != nil {
		return err
	}
	next := make([]*role, 0, len(plan))
	m.generation++
	byName := map[string]*role{}
	for _, s := range plan {
		r := m.byName[s.Name]
		if r == nil || !reflect.DeepEqual(r.spec, s) {
			r = newRole(s)
			r.generation = m.generation
		}
		byName[s.Name] = r
		next = append(next, r)
	}
	var old []*role
	held := map[*role]*child{}
	prepared := map[*role]*child{}
	var attempted []*role
	defer func() {
		m.mu.Lock()
		m.candidates = nil
		m.mu.Unlock()
		if err != nil {
			err = errors.Join(err, m.rollback(next, prepared, old, attempted, held))
		} else {
			m.release(old)
		}
	}()
	for _, r := range m.roles {
		if byName[r.spec.Name] == r {
			continue
		}
		m.mu.Lock()
		if err = m.capacity(r); err != nil {
			m.mu.Unlock()
			return err
		}
		p, ready, stopped := r.current, r.state.Ready, r.state.State == "stopped"
		if !stopped && (!r.spec.Handoff || p == nil || !ready || byName[r.spec.Name] != nil && !byName[r.spec.Name].spec.Handoff) {
			m.mu.Unlock()
			return fmt.Errorf("%s 未就绪或缺少安全交接能力，保留原进程", r.spec.Name)
		}
		if stopped && byName[r.spec.Name] != nil {
			m.mu.Unlock()
			return fmt.Errorf("%s 已手动停止，请先恢复后再升级", r.spec.Name)
		}
		r.reserved = true
		m.mu.Unlock()
		old = append(old, r)
		held[r] = p
	}
	for _, r := range next {
		if r == m.byName[r.spec.Name] || !r.spec.Handoff {
			continue
		}
		for _, dep := range r.spec.DependsOn {
			target := byName[dep]
			m.mu.Lock()
			ready := target.state.Ready
			m.mu.Unlock()
			if !ready && prepared[target] == nil {
				return fmt.Errorf("%s 的依赖 %s 尚未就绪", r.spec.Name, dep)
			}
		}
		p, e := start(r.spec, roleWriter{m, r})
		if e != nil {
			return e
		}
		prepared[r] = p
		m.mu.Lock()
		r.setLocked("preparing", p.cmd.Process.Pid, false)
		m.candidates = append(m.candidates, r)
		m.mu.Unlock()
		if e = p.change(m.run, standby); e != nil {
			return e
		}
		if e = p.spec.Health.check(m.run); e != nil {
			return fmt.Errorf("%s 预热检查失败: %w", r.spec.Name, e)
		}
	}
	for _, r := range slices.Backward(old) {
		if p := held[r]; p != nil {
			attempted = append(attempted, r)
			if err = p.change(m.run, paused); err != nil {
				return err
			}
			m.set(r, paused, p.cmd.Process.Pid, false)
		}
	}
	for _, r := range next {
		p := prepared[r]
		if p == nil {
			continue
		}
		if err = p.change(m.run, active); err != nil {
			return err
		}
		if err = p.spec.Readiness.check(m.run); err != nil {
			return fmt.Errorf("%s 接管检查失败: %w", r.spec.Name, err)
		}
	}
	if action != "reload" {
		if err = m.observe(prepared); err != nil {
			return err
		}
	}
	for r, p := range prepared {
		report, ok := p.latest()
		if !ok || p.finished() || !report.Ready || report.Phase != active || report.ID != p.sequence {
			return fmt.Errorf("%s 在提交前失去就绪状态", r.spec.Name)
		}
		m.record(r, p, report, true)
		r.current = p
	}
	previous := m.byName
	m.mu.Lock()
	m.roles, m.byName = next, byName
	m.candidates = nil
	m.mu.Unlock()
	for _, r := range next {
		if previous[r.spec.Name] != r {
			go m.supervise(r, prepared[r])
		}
	}
	for _, r := range slices.Backward(old) {
		r.send("retire")
		<-r.stopped
		if p := held[r]; p != nil {
			m.drain(r, p)
		}
	}
	return nil
}

// 整组持续就绪才提交。每轮读取回执，外部探针遵守各自的检查间隔。
func (m *Manager) observe(prepared map[*role]*child) error {
	if len(prepared) == 0 {
		return nil
	}
	var window time.Duration
	for r := range prepared {
		window = max(window, r.spec.Observation)
	}
	deadline := time.Now().Add(window)
	next := map[*Probe]time.Time{}
	for {
		for r, p := range prepared {
			report, ok := p.latest()
			if p.finished() || !ok || report.ID != p.sequence || report.Phase != active || !report.Ready || !report.Healthy {
				return fmt.Errorf("%s 在观察期退出或失去就绪状态", r.spec.Name)
			}
			for _, probe := range []*Probe{&p.spec.Health, &p.spec.Readiness} {
				if time.Now().Before(next[probe]) {
					continue
				}
				if err := probe.check(m.run); err != nil {
					return fmt.Errorf("%s 观察期探测失败: %w", r.spec.Name, err)
				}
				next[probe] = time.Now().Add(probe.Interval)
			}
			m.mu.Lock()
			r.state.State = "observing"
			r.state.Metrics = report.Metrics
			r.state.HeartbeatAt = &report.At
			m.mu.Unlock()
		}
		if left := time.Until(deadline); left <= 0 {
			return m.run.Err()
		} else {
			select {
			case <-m.run.Done():
				return m.run.Err()
			case <-time.After(min(left, dependencyPoll)):
			}
		}
	}
}

// 退役进程已确认停领。未确认的候选单独隔离，不能冒充排空成功。
func (m *Manager) drain(r *role, p *child) {
	done := m.track(r, p, nil)
	select {
	case <-done:
	case <-time.After(min(p.spec.StopTimeout, quickDrain)):
	}
}

func (m *Manager) track(r *role, p *child, confirmed chan struct{}) <-chan struct{} {
	done := make(chan struct{})
	m.mu.Lock()
	r.drained = done
	state := draining
	if confirmed != nil {
		state = "pause_failed"
	}
	r.setLocked(state, p.cmd.Process.Pid, false)
	m.retiring = append(m.retiring, r)
	m.mu.Unlock()
	m.retired.Go(func() {
		defer close(done)
		if confirmed != nil {
			for !p.finished() {
				select {
				case <-m.run.Done():
					_ = p.input.Close()
				case <-p.exited:
				case <-time.After(reportInterval):
					if p.change(m.run, paused) != nil {
						continue
					}
				}
				break
			}
			m.set(r, draining, p.cmd.Process.Pid, false)
			close(confirmed)
		}
		if !p.finished() {
			if err := p.send(draining); err != nil {
				_ = p.input.Close()
			}
		}
		if err := m.waitDrain(r, p); err != nil {
			fmt.Fprintf(roleWriter{m, r}, "排空进程退出异常: %v\n", err)
		}
		m.mu.Lock()
		m.retiring = slices.DeleteFunc(m.retiring, func(v *role) bool { return v == r })
		m.mu.Unlock()
	})
	return done
}

func (m *Manager) waitDrain(r *role, p *child) error {
	timer := time.NewTimer(r.spec.DrainWarn)
	defer timer.Stop()
	select {
	case <-p.done:
		return p.result
	case <-timer.C:
		fmt.Fprintf(roleWriter{m, r}, "排空超过 %s，继续等待进程 %d 的在途工作\n", r.spec.DrainWarn, p.cmd.Process.Pid)
		return p.wait()
	}
}

func (p *child) finished() bool {
	select {
	case <-p.exited:
		return true
	default:
		return false
	}
}

func (m *Manager) release(old []*role) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range old {
		r.reserved = false
	}
	m.recovering = false
}

func (m *Manager) rollback(next []*role, prepared map[*role]*child, old, attempted []*role, held map[*role]*child) error {
	var pending []chan struct{}
	var failure error
	for _, r := range slices.Backward(next) {
		p := prepared[r]
		if p == nil || p.finished() {
			continue
		}
		if p.sequence == 0 {
			p.stop()
			continue
		}
		if err := p.change(m.run, paused); err != nil && !p.finished() {
			ack := make(chan struct{})
			m.track(r, p, ack)
			pending = append(pending, ack)
			failure = errors.Join(failure, fmt.Errorf("%s 停领未确认，已隔离并等待恢复: %w", r.spec.Name, err))
		} else {
			m.drain(r, p)
		}
	}
	// 原版按依赖顺序恢复。每个角色只在上游已恢复后继续。
	restore := func() error {
		for len(attempted) > 0 && m.run.Err() == nil {
			r := attempted[len(attempted)-1]
			p := held[r]
			if !p.finished() {
				if err := p.change(m.run, active); err != nil && !p.finished() {
					return fmt.Errorf("恢复旧进程 %s 失败: %w", r.spec.Name, err)
				}
				if report, ok := p.latest(); ok {
					m.record(r, p, report, report.Ready)
				}
			}
			attempted = attempted[:len(attempted)-1]
		}
		return nil
	}
	if len(pending) == 0 {
		if failure = restore(); failure == nil {
			m.release(old)
			return nil
		}
	}
	m.mu.Lock()
	m.recovering = true
	m.mu.Unlock()
	m.retired.Go(func() {
		defer m.release(old)
		for _, ack := range pending {
			select {
			case <-ack:
			case <-m.run.Done():
				return
			}
		}
		for m.run.Err() == nil {
			if restore() == nil {
				return
			}
			select {
			case <-m.run.Done():
				return
			case <-time.After(reportInterval):
			}
		}
	})
	return failure
}
