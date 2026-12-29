package schedule

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type sample struct {
	Task
	config func(*Task)
	run    func(context.Context) error
}

func (s *sample) Configure()                        { s.config(&s.Task) }
func (s *sample) Execute(ctx context.Context) error { return s.run(ctx) }
func regular(name string, run func(context.Context) error) *sample {
	return &sample{config: func(t *Task) { t.Name = name; t.EverySeconds(1); t.WithoutOverlapping() }, run: run}
}

func TestRegistration(t *testing.T) {
	item := regular("report", nil)
	if _, err := New(item, item); err == nil {
		t.Fatal("未拒绝重名")
	}
	for _, bad := range []func(*Task){
		func(t *Task) { t.Name = "missing" },
		func(t *Task) { t.Name = "interval"; t.EverySeconds(0) },
		func(t *Task) { t.Name = "bad"; t.Cron = "now" },
		func(t *Task) { t.Name = "both"; t.Cron = "0 * * * *"; t.EverySeconds(1) },
		func(t *Task) { t.Name = "bad name"; t.EverySeconds(1) },
		func(t *Task) { t.Name = "negative"; t.EverySeconds(-1) },
	} {
		if _, err := New(&sample{config: bad}); err == nil {
			t.Fatal("无效任务配置应失败")
		}
	}
	disabled := regular("hidden", nil)
	disabled.config = func(t *Task) { t.Disabled = true }
	cronJob := &sample{config: func(t *Task) { t.Name = "daily"; t.Cron = "0 0 * * *" }}
	s, err := New(disabled, cronJob)
	if err != nil || s.Count() != 1 {
		t.Fatal(err)
	}
}

func TestClusterRunAndCancel(t *testing.T) {
	srv := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: srv.Addr()})
	defer client.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan bool, 2)
	done := make(chan error, 2)
	var group []*Scheduler
	for range 2 {
		s, err := New(regular("same", func(ctx context.Context) error { started <- true; <-ctx.Done(); return ctx.Err() }))
		if err != nil {
			t.Fatal(err)
		}
		s.Cluster, err = NewCluster(client, "live")
		if err != nil {
			t.Fatal(err)
		}
		group = append(group, s)
		go func() { done <- s.Run(ctx) }()
	}
	select {
	case <-started:
	case <-time.After(4 * time.Second):
		t.Fatal("未触发集群任务")
	}
	select {
	case <-started:
		t.Fatal("两个节点重复执行")
	case <-time.After(1100 * time.Millisecond):
	}
	cancel()
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if group[0].Run(ctx) == nil {
		t.Fatal("调度器不能重复启动")
	}
	if keys := srv.Keys(); len(keys) != 1 || keys[0] != "thinkgo:schedule:{live}:last:same" {
		t.Fatal("停机应释放主调度和任务租约，仅保留防重时间槽", keys)
	}
}

func TestTaskTimeoutAndClosedRedis(t *testing.T) {
	job := regular("deadline", func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
	job.Timeout = 10 * time.Millisecond
	s, err := New(job)
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan Result, 1)
	s.Report = func(r Result) { result <- r }
	now := time.Now().UTC().Truncate(time.Second)
	s.reset(now)
	s.tick(t.Context(), now.Add(time.Second))
	s.active.Wait()
	if !errors.Is((<-result).Err, context.DeadlineExceeded) {
		t.Fatal("任务超过时限未收到取消信号")
	}
	srv := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: srv.Addr()})
	s.Cluster, err = NewCluster(client, "disconnected")
	if err != nil {
		t.Fatal(err)
	}
	client.Close()
	s.tick(t.Context(), now.Add(2*time.Second))
	if r := <-result; r.Err == nil || r.Name != "" {
		t.Fatal("失去协调时不应执行任务", r)
	}
}

func TestSkipMissedAndBusy(t *testing.T) {
	now := time.Unix(100, 0).UTC()
	var count atomic.Int32
	started := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, err := New(regular("slow", func(ctx context.Context) error {
		count.Add(1)
		started <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}))
	if err != nil {
		t.Fatal(err)
	}
	s.reset(now)
	// 进程挂起五秒，已经到期的任务一律不补跑。
	s.tick(ctx, now.Add(5*time.Second))
	if s.entries[0].running.Load() {
		t.Fatal("错误补跑")
	}
	s.tick(ctx, now.Add(6*time.Second))
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("没有触发")
	}
	s.tick(ctx, now.Add(7*time.Second))
	cancel()
	s.active.Wait()
	if count.Load() != 1 {
		t.Fatal("同一任务重叠")
	}
}
func TestFailureIsolation(t *testing.T) {
	events := make(chan Result, 2)
	panics := regular("panic", func(context.Context) error { panic("故障") })
	failing := regular("failure", func(context.Context) error { return errors.New("故障") })
	s, err := New(panics, failing)
	if err != nil {
		t.Fatal(err)
	}
	s.Report = func(r Result) { events <- r }
	now := time.Unix(10, 0).UTC()
	s.reset(now)
	s.tick(t.Context(), now.Add(time.Second))
	s.active.Wait()
	if len(events) != 2 || (<-events).Err == nil || (<-events).Err == nil {
		t.Fatal("故障未隔离")
	}
}
func TestLeaderFailoverAndSlot(t *testing.T) {
	srv := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: srv.Addr()})
	defer client.Close()
	ctx := t.Context()
	if _, err := NewCluster(client, ""); err == nil {
		t.Fatal("缺少隔离命名空间")
	}
	a, err := NewCluster(client, "test")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := NewCluster(client, "test")
	if ok, err := a.lead(ctx); err != nil || !ok {
		t.Fatal(err)
	}
	if ok, _ := b.lead(ctx); ok {
		t.Fatal("双主")
	}
	slot := time.Unix(100, 0)
	if ok, err := a.claim(ctx, "task", slot, "run1"); err != nil || !ok {
		t.Fatal(err)
	}
	if ok, _ := a.claim(ctx, "task", slot.Add(time.Second), "run2"); ok {
		t.Fatal("重叠执行")
	}
	srv.FastForward(leaderTTL + time.Second)
	if ok, err := b.lead(ctx); err != nil || !ok {
		t.Fatal("未接管", err)
	}
	if ok, _ := a.claim(ctx, "other", slot, ""); ok {
		t.Fatal("过期主仍可触发")
	}
	if ok, _ := b.claim(ctx, "task", slot, "run2"); ok {
		t.Fatal("已触发的时间点被重复执行")
	}
	if ok, _ := b.claim(ctx, "task", slot.Add(time.Second), "run2"); ok {
		t.Fatal("已因重叠跳过的时间点不能再次触发")
	}
	if ok, _ := b.claim(ctx, "task", slot.Add(2*time.Second), "run2"); !ok {
		t.Fatal("新时间点无法执行")
	}
	if ok, _ := a.touch(ctx, "task", "run1", false); ok {
		t.Fatal("过期实例释放了新租约")
	}
	if ok, _ := b.touch(ctx, "task", "run2", true); !ok {
		t.Fatal("无法续期")
	}
	if ok, _ := b.touch(ctx, "task", "run2", false); !ok {
		t.Fatal("无法释放")
	}
}
