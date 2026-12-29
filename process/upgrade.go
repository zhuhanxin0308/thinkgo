package process

import (
	"context"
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
	case action == "upgrade" && m.Upgrade != nil:
		var finish func(bool)
		specs, finish, err = m.Upgrade(m.run)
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
	byName := map[string]*role{}
	for _, s := range plan {
		r := m.byName[s.Name]
		if r == nil || !reflect.DeepEqual(r.spec, s) {
			r = newRole(s)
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
			// 候选可能已经开始领取。先确认它停止领取，才能恢复原版。
			for _, r := range slices.Backward(next) {
				if p := prepared[r]; p != nil {
					if p.sequence == 0 {
						p.stop()
					} else {
						pauseErr := p.change(context.Background(), paused)
						done := m.drain(r, p)
						if pauseErr != nil {
							// 没有暂停回执时只接受进程确实退出的证据，禁止抢占。
							<-done
						}
					}
				}
			}
			for _, r := range slices.Backward(attempted) {
				p := held[r]
				if e := p.change(context.Background(), active); e != nil {
					err = errors.Join(err, fmt.Errorf("恢复旧进程 %s 失败: %w", r.spec.Name, e))
				} else if report, ok := p.latest(); ok {
					m.record(r, p, report, report.Ready)
				}
			}
		}
		m.mu.Lock()
		for _, r := range old {
			r.reserved = false
		}
		m.mu.Unlock()
	}()
	for _, r := range m.roles {
		if byName[r.spec.Name] == r {
			continue
		}
		m.mu.Lock()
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
	for r, p := range prepared {
		report, ok := p.latest()
		if !ok || !report.Ready || report.Phase != active {
			return fmt.Errorf("%s 在提交前失去就绪状态", r.spec.Name)
		}
		m.record(r, p, report, true)
		r.current = p
	}
	previous := m.byName
	m.mu.Lock()
	m.roles, m.byName = next, byName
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

// 退役进程已停止领取任务，不再执行健康重启或超时强杀。
func (m *Manager) drain(r *role, p *child) <-chan struct{} {
	if err := p.send(draining); err != nil {
		_ = p.input.Close()
	}
	m.set(r, draining, p.cmd.Process.Pid, false)
	done := make(chan struct{})
	m.mu.Lock()
	r.drained = done
	m.retiring = append(m.retiring, r)
	m.mu.Unlock()
	m.retired.Go(func() {
		defer close(done)
		if err := <-p.done; err != nil {
			fmt.Fprintf(roleWriter{m, r}, "排空进程退出异常: %v\n", err)
		}
		m.mu.Lock()
		m.retiring = slices.DeleteFunc(m.retiring, func(v *role) bool { return v == r })
		m.mu.Unlock()
	})
	select {
	case <-done:
	case <-time.After(min(p.spec.StopTimeout, quickDrain)):
	}
	return done
}
