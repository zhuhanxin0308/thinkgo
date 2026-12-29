package process

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

const (
	lifecycleKey   = "THINKGO_LIFECYCLE"   // 管理器为每个实例分配的独立回执目录。
	reportInterval = time.Second           // 工作循环检查间隔。
	reportExpiry   = 5 * reportInterval    // 连续五秒没有回执才判定通信中断。
	commandBuffer  = 4                     // 交接期间最多缓冲四条有序指令。
	receiptPoll    = 25 * time.Millisecond // 交接期间等待子进程回执的间隔。
	standby        = "standby"             // 初始化完毕，尚未领取任务。
	active         = "active"              // 已允许领取任务。
	paused         = "paused"              // 已停止领取，允许恢复。
	draining       = "draining"            // 只等待尚未完成的任务。
)

// Metrics 只报告计数，不传输任务正文或环境变量。
type Metrics struct {
	Active         int64  `json:"active"`
	Succeeded      int64  `json:"succeeded"`
	Failed         int64  `json:"failed"`
	TimedOut       int64  `json:"timed_out"`
	LastFinishedAt *int64 `json:"last_finished_at,omitempty"`
}

// Lifecycle 的控制回调按顺序执行。Activate 失败必须保持暂停，Pause 成功后不得再领取任务。
// Drain 等待已经领取的任务完成，不能因管理器的普通停止时限而取消任务。
// 托管排空期间 Stats 可与 Drain 并发，Drain 返回后还会采集一次最终统计。
// Stats 必须快速返回并发安全的只读快照。
type Lifecycle struct {
	Live     func() error // 只检测执行循环是否卡死，依赖状态交给 Check。
	Check    func(context.Context) error
	Activate func() error
	Pause    func() error
	Drain    func() error
	Stats    func() Metrics
}

type instruction struct {
	ID    uint64
	Phase string
}
type receipt struct {
	instruction
	Healthy          bool
	Available        bool // 暂停期间仍检查依赖，但不能把可恢复误报为正在服务。
	Ready            bool
	FailedTransition bool
	At               int64
	Metrics
}
type mailbox struct {
	directory string
	commands  chan instruction
}
type mailboxKey struct{}

func (r *role) updateMetricsLocked(report receipt) {
	r.state.Metrics = report.Metrics
	r.state.HeartbeatAt = &report.At
}

// 停领重试和排空期间仅更新当前指令的统计，不改变状态和就绪标记。
func (m *Manager) refreshMetrics(r *role, p *child) {
	if report, ok := p.latest(); ok && report.ID == p.sequence {
		m.mu.Lock()
		r.updateMetricsLocked(report)
		m.mu.Unlock()
	}
}

func (b *mailbox) read(input io.Reader, cancel context.CancelFunc) {
	defer cancel()
	decoder := json.NewDecoder(input)
	for {
		var cmd instruction
		if decoder.Decode(&cmd) != nil {
			return
		}
		select {
		case b.commands <- cmd:
		default:
			return
		}
	}
}

func (b *mailbox) publish(r receipt, stats func() Metrics) error {
	if stats != nil {
		r.Metrics = stats()
	}
	r.At = time.Now().UnixMilli()
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tmp := filepath.Join(b.directory, "next")
	if err = os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	// Windows 读端打开文件时可能暂时拒绝替换，保留上次成功的完整回执。
	deadline := time.Now().Add(reportInterval)
	for {
		err = os.Rename(tmp, filepath.Join(b.directory, "status"))
		if err == nil || time.Now().After(deadline) {
			return err
		}
		time.Sleep(receiptPoll)
	}
}

// 主流程负责等待任务结束。上报失败也要继续排空，退出前收回上报协程。
func (b *mailbox) drain(r receipt, l Lifecycle, ticks <-chan time.Time) (err error) {
	if l.Stats == nil {
		return l.Drain()
	}
	stop, done := make(chan struct{}), make(chan struct{})
	var reportErr error
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-ticks:
				if e := b.publish(r, l.Stats); reportErr == nil {
					reportErr = e
				}
			}
		}
	}()
	defer func() {
		close(stop)
		<-done
		// 最后一次采样与定时上报串行，避免旧快照覆盖已完成任务。
		err = errors.Join(err, reportErr, b.publish(r, l.Stats))
	}()
	return l.Drain()
}

// Serve 允许同一份组件在独立命令和托管模式下运行。托管时必须等到明确的接管指令。
func Serve(ctx context.Context, l Lifecycle) error {
	if ctx == nil || l.Check == nil || l.Activate == nil || l.Pause == nil || l.Drain == nil {
		return errors.New("进程生命周期不完整")
	}
	b, _ := ctx.Value(mailboxKey{}).(*mailbox)
	check := func() error {
		probe, cancel := context.WithTimeout(ctx, checkTimeout)
		defer cancel()
		return l.Check(probe)
	}
	if b == nil {
		if err := check(); err != nil {
			return err
		}
		if err := l.Activate(); err != nil {
			return err
		}
		<-ctx.Done()
		return errors.Join(l.Pause(), l.Drain())
	}
	r := receipt{instruction: instruction{Phase: standby}}
	ticker := time.NewTicker(reportInterval)
	defer ticker.Stop()
	defer func() {
		if r.Phase == active {
			_ = l.Pause()
		}
		if r.Phase != draining {
			_ = l.Drain()
		}
	}()
	for {
		r.Healthy = l.Live == nil || l.Live() == nil
		r.Available = r.Healthy && r.Phase != draining && check() == nil
		r.Ready = (r.Phase == standby || r.Phase == active) && r.Available
		if r.Healthy {
			_ = Heartbeat()
		}
		err := b.publish(r, l.Stats)
		if r.Phase == draining {
			return errors.Join(err, b.drain(r, l, ticker.C))
		}
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		case cmd := <-b.commands:
			var err error
			switch cmd.Phase {
			case active:
				if r.Phase != active {
					err = check()
					if err == nil {
						err = l.Activate()
					}
				}
			case paused, draining:
				if r.Phase == active {
					err = l.Pause()
				}
			default:
				return errors.New("未知交接指令")
			}
			r.ID = cmd.ID
			r.FailedTransition = err != nil
			if err == nil {
				r.Phase = cmd.Phase
			}
		}
	}
}

func (p *child) latest() (receipt, bool) {
	var r receipt
	raw, err := os.ReadFile(filepath.Join(p.directory, "status"))
	if err != nil || json.Unmarshal(raw, &r) != nil {
		return r, false
	}
	return r, time.Since(time.UnixMilli(r.At)) < reportExpiry
}

// 交接指令只能由持有管理器切换锁的一方发送。超时后仍可用更高的序号请求恢复。
func (p *child) send(phase string) error {
	p.sequence++
	return json.NewEncoder(p.input).Encode(instruction{p.sequence, phase})
}

func (p *child) change(ctx context.Context, phase string) error {
	if phase != standby {
		if err := p.send(phase); err != nil {
			return err
		}
	}
	timer := time.NewTimer(p.spec.StopTimeout)
	defer timer.Stop()
	tick := time.NewTicker(receiptPoll)
	defer tick.Stop()
	for {
		if r, ok := p.latest(); ok && r.ID == p.sequence {
			if r.FailedTransition {
				return fmt.Errorf("%s 拒绝切换到 %s", p.spec.Name, phase)
			}
			if r.Phase == phase && (r.Ready || phase == paused) {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.exited:
			return fmt.Errorf("%s 在交接前退出", p.spec.Name)
		case <-timer.C:
			last, _ := p.latest()
			return fmt.Errorf("%s 等待 %s 超时，最后回执 %s #%d", p.spec.Name, phase, last.Phase, last.ID)
		case <-tick.C:
		}
	}
}
