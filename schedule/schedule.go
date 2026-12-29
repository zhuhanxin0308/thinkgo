// Package schedule 将应用声明的时间计划合并到一个调度循环，单机无需外部存储。
package schedule

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/robfig/cron/v3"
)

const (
	defaultConcurrency = 32          // 单个调度器同时执行的任务数，满载跳过，不补跑。
	SkipCapacity       = "capacity"  // 调度器容量不足。
	SkipAdmission      = "admission" // 项目执行权校验未通过。
	resolution         = time.Second // 触发精度为一秒，超过当前时间槽即丢弃。
	maxIntervalSeconds = 9223372036  // time.Duration 能表示的最大完整秒数。
)

var validName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$`)

// Task 由应用嵌入。Configure 仅声明计划，不执行任务。
type Task struct {
	// Authorize 可用稳定执行编号在项目持久化存储中申请执行权。
	Authorize   func(context.Context, Execution) (bool, error)
	Name        string
	Cron        string
	Timeout     time.Duration
	Disabled    bool
	every       int64
	intervalSet bool
	exclusive   bool
}

func (t *Task) ScheduleSpec() *Task        { return t }
func (t *Task) EverySeconds(seconds int64) { t.every = seconds; t.intervalSet = true }
func (t *Task) WithoutOverlapping()        { t.exclusive = true }

// Job 是源码发现的类型契约。执行期间可通过上下文接收停止通知。
type Job interface {
	Configure()
	ScheduleSpec() *Task
	Execute(context.Context) error
}

type Result struct {
	Skipped     string
	Started     bool // 已经进入任务执行阶段，区别于协调失败。
	Name        string
	ScheduledAt int64 // UTC Unix 毫秒。
	Duration    time.Duration
	Err         error
}

type entry struct {
	task    Task
	plan    cron.Schedule
	job     Job
	next    time.Time
	running atomic.Bool
}

type Scheduler struct {
	Concurrency int
	inFlight    atomic.Int64
	cursor      int
	leadCtx     context.Context
	loseLead    context.CancelFunc
	expiry      *time.Timer
	entries     []*entry
	active      sync.WaitGroup
	started     atomic.Bool
	mu          sync.Mutex
	stop        context.CancelFunc
	stopped     chan struct{}
	lastTick    atomic.Int64
	// Lock 仅用于单机多代调度器之间的互斥，集群使用 Redis 租约。
	Lock    func(string) (func(), error)
	Started func()
	Cluster *Cluster
	Report  func(Result) // 可能由多个任务并发调用。
}

type interval time.Duration

func (i interval) Next(now time.Time) time.Time {
	// 固定到 Unix 时间轴，让不同机器即使启动时刻不同也使用同一触发点。
	seconds := int64(time.Duration(i) / time.Second)
	n := now.Unix()
	return time.Unix(n-n%seconds+seconds, 0).UTC()
}

func (t Task) parse() (cron.Schedule, error) {
	if !validName.MatchString(t.Name) || t.Timeout < 0 {
		return nil, errors.New("计划名称或超时时间无效")
	}
	if t.intervalSet {
		if t.Cron != "" || t.every <= 0 || t.every > maxIntervalSeconds {
			return nil, errors.New("必须选择唯一的正整数秒间隔或 Cron 表达式")
		}
		return interval(time.Duration(t.every) * time.Second), nil
	}
	if len(strings.Fields(t.Cron)) != 5 || strings.Contains(t.Cron, "=") {
		return nil, errors.New("需要 UTC 五段 Cron 表达式")
	}
	return cron.ParseStandard(t.Cron)
}

func New(jobs ...Job) (*Scheduler, error) {
	s := &Scheduler{}
	seen := make(map[string]bool)
	for _, job := range jobs {
		if job == nil {
			return nil, errors.New("定时任务不能为空")
		}
		job.Configure()
		spec := *job.ScheduleSpec()
		if spec.Disabled {
			continue
		}
		plan, err := spec.parse()
		if err != nil {
			return nil, fmt.Errorf("定时任务 %q: %w", spec.Name, err)
		}
		if seen[spec.Name] {
			return nil, fmt.Errorf("定时任务重名 %q", spec.Name)
		}
		seen[spec.Name] = true
		s.entries = append(s.entries, &entry{task: spec, job: job, plan: plan})
	}
	return s, nil
}
func (s *Scheduler) Count() int { return len(s.entries) }
func (s *Scheduler) reset(now time.Time) {
	for _, e := range s.entries {
		e.next = e.plan.Next(now.UTC())
	}
}
func (s *Scheduler) report(r Result) {
	if s.Report != nil {
		s.Report(r)
	}
}

// Run 只调度启动以后的时刻，不保存待补跑列表。停止领取后等待已经启动的执行结束。
func (s *Scheduler) Run(ctx context.Context) error {
	if ctx == nil || !s.started.CompareAndSwap(false, true) {
		return errors.New("调度上下文无效或调度器已运行")
	}
	if s.Count() == 0 {
		return nil
	}
	if err := s.Resume(ctx); err != nil {
		return err
	}
	<-ctx.Done()
	return errors.Join(s.Pause(), s.Wait())
}

// Resume 只安排恢复以后的时间槽，不回放暂停或故障期间的计划。
func (s *Scheduler) Resume(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx == nil || ctx.Err() != nil || s.stop != nil || s.Concurrency < 0 {
		return errors.New("调度器已运行或上下文无效")
	}
	intake, stop := context.WithCancel(ctx)
	s.stop = stop
	s.stopped = make(chan struct{})
	s.reset(time.Now())
	s.lastTick.Store(time.Now().UnixMilli())
	go s.loop(intake, ctx)
	return nil
}

func (s *Scheduler) loop(intake, ctx context.Context) {
	defer close(s.stopped)
	timer := time.NewTimer(time.Until(time.Now().Truncate(resolution).Add(resolution)))
	defer timer.Stop()
	for {
		select {
		case <-intake.Done():
			return
		case <-timer.C:
			if intake.Err() != nil {
				return
			}
			now := time.Now().UTC()
			s.tick(ctx, now)
			s.lastTick.Store(time.Now().UnixMilli())
			timer.Reset(time.Until(time.Now().Truncate(resolution).Add(resolution)))
		}
	}
}

// Pause 等待最后一次领取结束，任务继续使用原来的上下文。
func (s *Scheduler) Pause() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stop != nil {
		s.stop()
		<-s.stopped
		s.stop = nil
		if s.Cluster != nil {
			s.clearLeadership(false)
			c := s.Cluster
			if _, err := c.eval(context.Background(), renew, []string{c.prefix + "leader"}, c.owner, 0); err != nil {
				// 领取循环已退出。协调不可用时租约自然到期，不允许无锁调度。
				s.report(Result{Err: err})
			}
		}
	}
	return nil
}

// 主动交接时在途任务保留运行租约，非主动失权时一并取消。
func (s *Scheduler) clearLeadership(cancelJobs bool) {
	if s.expiry != nil {
		s.expiry.Stop()
	}
	if cancelJobs && s.loseLead != nil {
		s.loseLead()
	}
	s.expiry, s.loseLead, s.leadCtx = nil, nil, nil
}

func (s *Scheduler) Wait() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stop != nil {
		return errors.New("排空前必须先暂停调度")
	}
	s.active.Wait()
	return nil
}

func (s *Scheduler) Check() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stop != nil && time.Since(time.UnixMilli(s.lastTick.Load())) > resolution+redisTimeout+resolution {
		return errors.New("调度循环未按期推进")
	}
	return nil
}

func (s *Scheduler) tick(ctx context.Context, now time.Time) {
	leader := true
	if s.Cluster != nil {
		var err error
		leader, err = s.Cluster.lead(ctx)
		if leader && err == nil {
			if s.expiry == nil || !s.expiry.Stop() || s.leadCtx.Err() != nil {
				s.leadCtx, s.loseLead = context.WithCancel(ctx)
			}
			s.expiry = time.AfterFunc(leaderTTL-redisTimeout, s.loseLead)
			ctx = s.leadCtx
		} else {
			s.clearLeadership(true)
			leader = false
			if err != nil {
				s.report(Result{Err: err})
			}
		}
	}
	limit := s.Concurrency
	if limit == 0 {
		limit = defaultConcurrency
	}
	first := s.cursor
	for offset := range len(s.entries) {
		i := (first + offset) % len(s.entries)
		e := s.entries[i]
		if ctx.Err() != nil {
			return
		}
		if e.next.IsZero() || now.Before(e.next) {
			continue
		}
		slot := e.next
		e.next = e.plan.Next(now)
		if !leader || now.Sub(slot) >= resolution {
			continue
		}
		if s.inFlight.Load() >= int64(limit) {
			s.report(Result{Name: e.task.Name, ScheduledAt: slot.UnixMilli(), Skipped: SkipCapacity})
			continue
		}
		if e.task.exclusive && !e.running.CompareAndSwap(false, true) {
			continue
		}
		s.cursor = (i + 1) % len(s.entries)
		s.inFlight.Add(1)
		s.active.Go(func() { defer s.inFlight.Add(-1); s.execute(ctx, e, slot) })
	}
}

func (s *Scheduler) execute(parent context.Context, e *entry, slot time.Time) {
	if e.task.exclusive {
		defer e.running.Store(false)
	}
	if parent.Err() != nil {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	if e.task.Timeout > 0 {
		var timeout context.CancelFunc
		ctx, timeout = context.WithTimeout(ctx, e.task.Timeout)
		defer timeout()
	}
	result := Result{Name: e.task.Name, ScheduledAt: slot.UnixMilli()}
	start := time.Now()
	claimed := false
	defer func() {
		if recover() != nil {
			result.Err = errors.New("定时任务发生 panic")
		}
		if !claimed && result.Err == nil {
			return
		}
		result.Duration = time.Since(start)
		s.report(result)
	}()
	if s.Cluster != nil {
		release, err := s.Cluster.acquire(ctx, cancel, e.task, slot)
		if err != nil || release == nil {
			result.Err = err
			return
		}
		defer release()
		if time.Since(slot) >= resolution {
			return
		}
	} else if e.task.exclusive && s.Lock != nil {
		release, err := s.Lock(e.task.Name)
		if err != nil || release == nil {
			result.Err = err
			return
		}
		defer release()
	}
	ex := Execution{Name: e.task.Name, ScheduledAt: slot.UnixMilli()}
	if s.Cluster != nil {
		ex.Namespace = s.Cluster.namespace
	}
	ex.ID = fmt.Sprintf("%s/%s/%d", ex.Namespace, ex.Name, ex.ScheduledAt)
	ctx = context.WithValue(ctx, executionKey{}, ex)
	if e.task.Authorize != nil {
		if ctx.Err() != nil {
			return
		}
		ok, err := e.task.Authorize(ctx, ex)
		if err != nil {
			result.Err = err
			return
		}
		if !ok {
			result.Skipped = SkipAdmission
			s.report(result)
			return
		}
	}
	claimed = true
	result.Started = true
	if s.Started != nil {
		s.Started()
	}
	if ctx.Err() == nil {
		result.Err = e.job.Execute(ctx)
	}
	if result.Err == nil {
		result.Err = ctx.Err()
	}
}

// Execution 在不同进程和同一集群的相同时间槽内拥有相同 ID。
type Execution struct {
	ID, Namespace, Name string
	ScheduledAt         int64 // 计划时间，UTC Unix 毫秒。
}
type executionKey struct{}

func ExecutionFrom(ctx context.Context) (Execution, bool) {
	v, ok := ctx.Value(executionKey{}).(Execution)
	return v, ok
}
