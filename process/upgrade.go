package process

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"time"
)

const quickDrain = 500 * time.Millisecond // 短任务在返回管理结果前可完成退出，慢任务改为后台排空。

// 发布允许缩减副本。整组停用必须先由旧版显式重读配置，防止清单遗漏造成误停。
func (m *Manager) checkReleaseRoles(plan []Spec) error {
	roles := make(map[string]bool, len(plan))
	for _, s := range plan {
		if s.Handoff {
			roles[s.Role] = true
		}
	}
	for _, r := range m.roles {
		if r.spec.Handoff && !roles[r.spec.Role] {
			return fmt.Errorf("新版本缺少角色 %s，如需移除请先在旧版显式禁用并执行 reload", r.spec.Role)
		}
	}
	if len(plan) == 0 {
		return errors.New("新版本没有可托管的进程，拒绝空发布计划")
	}
	return nil
}

// 同批上游必须仍处于当前交接阶段。读回执不占用管理器锁。
func (m *Manager) checkDependencies(r *role, byName map[string]*role, prepared map[*role]*child, phase string) error {
	for _, name := range r.spec.DependsOn {
		if p := prepared[byName[name]]; p != nil {
			if _, ok := p.readyReport(phase); !ok {
				return fmt.Errorf("%s 的候选依赖 %s 失去就绪状态", r.spec.Name, name)
			}
		}
	}
	m.mu.Lock()
	dep := r.blockedBy(byName, prepared)
	m.mu.Unlock()
	if dep != "" {
		return fmt.Errorf("%s 的依赖 %s 尚未就绪", r.spec.Name, dep)
	}
	return nil
}

func (p *child) readyReport(phase string) (receipt, bool) {
	report, ok := p.latest()
	return report, ok && !p.finished() && report.ID == p.sequence && report.Phase == phase && report.Ready && report.Healthy
}

// 仅在回滚时接纳因上游失效已确认停领的实例。交接仍会再发一次暂停指令等待确认。
func (r *role) canPauseLocked(action string, roles map[string]*role) bool {
	if r.current == nil || r.current.finished() {
		return false
	}
	if r.blockedBy(roles, nil) != "" {
		return action == "rollback" && r.state.State == paused
	}
	return r.state.Ready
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
	if action != "reload" {
		if err = m.checkReleaseRoles(plan); err != nil {
			return err
		}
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
		if err != nil {
			err = errors.Join(err, m.rollback(next, prepared, old, attempted, held))
			m.mu.Lock()
			m.candidates = nil
			m.mu.Unlock()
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
		p, target := r.current, byName[r.spec.Name]
		stopped := r.state.State == "stopped"
		cooperative := r.spec.Handoff && (target == nil || target.spec.Handoff)
		blocked := r.state.State == "waiting" && r.blockedBy(m.byName, nil) != ""
		idle := action == "rollback" && (r.state.State == "cooldown" || blocked) && p == nil && r.state.PID == 0 && r.state.Active == 0
		if !stopped && (!cooperative || !idle && !r.canPauseLocked(action, m.byName)) {
			m.mu.Unlock()
			return fmt.Errorf("%s 未就绪或缺少安全交接能力，保留原进程", r.spec.Name)
		}
		if stopped && target != nil {
			m.mu.Unlock()
			return fmt.Errorf("%s 已手动停止，请先恢复后再升级", r.spec.Name)
		}
		// 仅已退出的实例需要提前阻止试启。仍在工作的旧版继续正常监控，直到真正停领。
		r.reserved = p == nil
		m.mu.Unlock()
		old = append(old, r)
		held[r] = p
	}
	for _, r := range next {
		if r == m.byName[r.spec.Name] || !r.spec.Handoff {
			continue
		}
		if err = m.checkDependencies(r, byName, prepared, standby); err != nil {
			return err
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
			m.mu.Lock()
			if r.current != p || !r.canPauseLocked(action, m.byName) {
				m.mu.Unlock()
				return fmt.Errorf("%s 在预热期间已变更或失去就绪状态", r.spec.Name)
			}
			r.reserved, r.state.Ready = true, false
			m.mu.Unlock()
			attempted = append(attempted, r)
			if err = p.change(m.run, paused); err != nil {
				return err
			}
			m.refreshMetrics(r, p)
			m.set(r, paused, p.cmd.Process.Pid, false)
		}
	}
	if err = m.activate(next, byName, prepared, action != "reload"); err != nil {
		return err
	}
	previous := m.byName
	m.mu.Lock()
	// 最后一轮探测期间上游仍可能变化。与切换进程表在同一临界区复核。
	if err = m.run.Err(); err != nil {
		m.mu.Unlock()
		return err
	}
	for r, p := range prepared {
		if p.finished() || r.blockedBy(byName, prepared) != "" {
			m.mu.Unlock()
			return fmt.Errorf("%s 在提交前退出或失去依赖", r.spec.Name)
		}
	}
	for r, p := range prepared {
		r.setLocked("running", p.cmd.Process.Pid, true)
	}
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

// 从首次接管到提交前持续核对回执和依赖，不让慢探针或交接指令阻塞停领。
func (m *Manager) activate(next []*role, byName map[string]*role, prepared map[*role]*child, observe bool) (err error) {
	if len(prepared) == 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(m.run)
	failed := make(chan error, 1)
	go func() {
		defer close(failed)
		tick := time.NewTicker(dependencyPoll)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if problem := m.checkCandidates(byName, prepared); problem != nil {
					failed <- problem
					cancel()
					return
				}
			}
		}
	}()
	// 回滚或正式托管会继续写入指令序号，先等本次检查退出。
	defer func() {
		cancel()
		if problem := <-failed; problem != nil {
			err = problem
		}
	}()
	var window time.Duration
	for _, r := range next {
		p := prepared[r]
		if p == nil {
			continue
		}
		if err = m.checkDependencies(r, byName, prepared, active); err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = p.change(ctx, active); err != nil {
			return err
		}
		m.mu.Lock()
		r.current = p
		m.mu.Unlock()
		if err = p.spec.Readiness.check(ctx); err != nil {
			return fmt.Errorf("%s 接管检查失败: %w", r.spec.Name, err)
		}
		window = max(window, r.spec.Observation)
	}
	if observe {
		m.mu.Lock()
		for r := range prepared {
			r.state.State = "observing"
		}
		m.mu.Unlock()
		if err = observeProbes(ctx, prepared, window); err != nil {
			return err
		}
	}
	return m.checkCandidates(byName, prepared)
}

func (m *Manager) checkCandidates(byName map[string]*role, prepared map[*role]*child) error {
	for r, p := range prepared {
		m.mu.Lock()
		dep := r.blockedBy(byName, prepared)
		activated := r.current == p
		m.mu.Unlock()
		if dep != "" {
			return fmt.Errorf("%s 在交接期间失去依赖 %s", r.spec.Name, dep)
		}
		if !activated {
			continue
		}
		report, ok := p.readyReport(active)
		if !ok {
			return fmt.Errorf("%s 在交接期间退出或失去就绪状态", r.spec.Name)
		}
		m.mu.Lock()
		r.updateMetricsLocked(report)
		m.mu.Unlock()
	}
	return nil
}

func observeProbes(ctx context.Context, prepared map[*role]*child, window time.Duration) error {
	deadline := time.Now().Add(window)
	next := map[*Probe]time.Time{}
	for {
		wake := deadline
		for r, p := range prepared {
			for _, probe := range []*Probe{&p.spec.Health, &p.spec.Readiness} {
				if !time.Now().Before(next[probe]) {
					if err := probe.check(ctx); err != nil {
						return fmt.Errorf("%s 观察期探测失败: %w", r.spec.Name, err)
					}
					next[probe] = time.Now().Add(probe.Interval)
				}
				if next[probe].Before(wake) {
					wake = next[probe]
				}
			}
		}
		if !time.Now().Before(deadline) {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Until(wake)):
		}
	}
}

// 仅对已经确认停领的进程发起排空。
func (m *Manager) drain(r *role, p *child) {
	done := m.track(r, p, nil)
	select {
	case <-done:
	case <-time.After(min(p.spec.StopTimeout, quickDrain)):
	}
}

func (m *Manager) track(r *role, p *child, confirmed chan struct{}) <-chan struct{} {
	done := make(chan struct{})
	state := draining
	if confirmed != nil {
		state = "pause_failed"
		m.refreshMetrics(r, p)
	}
	m.mu.Lock()
	r.drained = done
	r.setLocked(state, p.cmd.Process.Pid, false)
	m.candidates = slices.DeleteFunc(m.candidates, func(v *role) bool { return v == r })
	m.retiring = append(m.retiring, r)
	m.mu.Unlock()
	m.retired.Go(func() {
		defer close(done)
		if confirmed != nil {
			for !p.finished() {
				select {
				case <-m.run.Done():
					// 关闭管道只通知退出，不能据此认定已停领。
					_ = p.input.Close()
					<-p.exited
				case <-p.exited:
				case <-time.After(reportInterval):
					if p.change(m.run, paused) != nil {
						m.refreshMetrics(r, p)
						continue
					}
					m.set(r, draining, p.cmd.Process.Pid, false)
				}
				break
			}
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
	var ticks <-chan time.Time
	if p.spec.Handoff {
		ticker := time.NewTicker(reportInterval)
		defer ticker.Stop()
		ticks = ticker.C
	}
	for {
		select {
		case <-p.done:
			if last := p.final; last != nil && last.ID == p.sequence {
				m.mu.Lock()
				r.updateMetricsLocked(*last)
				m.mu.Unlock()
			}
			return p.result
		case <-timer.C:
			fmt.Fprintf(roleWriter{m, r}, "排空超过 %s，继续等待进程 %d 的在途工作\n", r.spec.DrainWarn, p.cmd.Process.Pid)
		case <-ticks:
			m.refreshMetrics(r, p)
		}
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
	// 同时请求所有候选停领，任何一个实例的回执和排空都不能延误其他实例停领。
	var wg sync.WaitGroup
	failed := make([]error, len(next))
	for i, r := range slices.Backward(next) {
		p := prepared[r]
		if p == nil || p.finished() {
			continue
		}
		wg.Go(func() {
			if p.sequence == 0 {
				p.stop()
			} else if err := p.change(m.run, paused); err != nil && !p.finished() {
				failed[i] = err
			} else {
				m.drain(r, p)
			}
		})
	}
	wg.Wait()
	var pending []chan struct{}
	var failure error
	for i, err := range failed {
		if err != nil {
			r := next[i]
			ack := make(chan struct{})
			m.track(r, prepared[r], ack)
			pending = append(pending, ack)
			failure = errors.Join(failure, fmt.Errorf("%s 候选进程停领未确认，仍可能领取任务，等待停领或退出后再恢复旧版: %w", r.spec.Name, err))
		}
	}
	// 按原依赖顺序尝试一次，逐个交还监控。失败的实例由日常监控继续恢复。
	restore := func() error {
		var result error
		for _, r := range slices.Backward(attempted) {
			p := held[r]
			m.mu.Lock()
			canRestore := m.run.Err() == nil && r.current == p && r.blockedBy(m.byName, nil) == ""
			m.mu.Unlock()
			if canRestore && !p.finished() {
				if err := p.change(m.run, active); err != nil && !p.finished() {
					fmt.Fprintf(roleWriter{m, r}, "恢复失败，继续监控: %v\n", err)
					result = errors.Join(result, fmt.Errorf("恢复旧进程 %s 失败: %w", r.spec.Name, err))
				} else if report, ok := p.readyReport(active); ok {
					ready := p.spec.Readiness.check(m.run) == nil
					m.mu.Lock()
					r.setLocked("running", p.cmd.Process.Pid, ready && r.blockedBy(m.byName, nil) == "")
					r.updateMetricsLocked(report)
					m.mu.Unlock()
				}
			}
			m.mu.Lock()
			r.reserved = false
			m.mu.Unlock()
		}
		return result
	}
	if len(pending) == 0 {
		defer m.release(old)
		return restore()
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
		_ = restore()
	})
	return failure
}
