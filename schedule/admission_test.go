package schedule

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestLimitSkipsAndRotates(t *testing.T) {
	started := make(chan string, 3)
	release := make(chan struct{})
	skipped := 0
	work := func(name string) Job {
		return regular(name, func(ctx context.Context) error {
			ex, ok := ExecutionFrom(ctx)
			if !ok || ex.Name != name || ex.ID == "" {
				t.Error("执行标识错误", ex)
			}
			started <- name
			<-release
			return nil
		})
	}
	s, err := New(work("one"), work("two"), work("three"))
	if err != nil {
		t.Fatal(err)
	}
	s.Concurrency = 1
	s.Report = func(r Result) {
		if r.Skipped == "capacity" {
			skipped++
		}
	}
	now := time.Now().Truncate(time.Second)
	s.reset(now)
	for _, name := range []string{"one", "two", "three"} {
		now = now.Add(time.Second)
		s.tick(t.Context(), now)
		select {
		case got := <-started:
			if got != name {
				t.Fatal(got)
			}
		case <-time.After(time.Second):
			t.Fatal("未执行", name)
		}
		release <- struct{}{}
		s.active.Wait()
	}
	if skipped != 6 {
		t.Fatal("超出容量的任务必须跳过", skipped)
	}
}
func TestExecutionAdmissionOnTwoSchedulers(t *testing.T) {
	ids := map[string]bool{}
	count := 0
	now := time.Now().Truncate(time.Second)
	for range 2 {
		j := regular("once", func(context.Context) error { count++; return nil })
		j.Authorize = func(ctx context.Context, ex Execution) (bool, error) {
			if ex.ScheduledAt != now.Add(time.Second).UnixMilli() {
				t.Error("时间槽错误")
			}
			if ids[ex.ID] {
				return false, nil
			}
			ids[ex.ID] = true
			return true, nil
		}
		s, err := New(j)
		if err != nil {
			t.Fatal(err)
		}
		s.reset(now)
		s.tick(t.Context(), now.Add(time.Second))
		s.active.Wait()
	}
	if count != 1 || len(ids) != 1 {
		t.Fatal(count, ids)
	}
}
func TestLosingLeadershipCancelsExecution(t *testing.T) {
	srv := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: srv.Addr()})
	defer client.Close()
	started := make(chan context.Context, 1)
	s, err := New(regular("lease", func(ctx context.Context) error {
		started <- ctx
		<-ctx.Done()
		return ctx.Err()
	}))
	if err != nil {
		t.Fatal(err)
	}
	s.Cluster, err = NewCluster(client, "check")
	if err != nil {
		t.Fatal(err)
	}
	other, err := NewCluster(client, "check")
	if err != nil {
		t.Fatal(err)
	}
	var failures int
	s.Report = func(r Result) {
		if r.Name == "" && r.Err != nil {
			failures++
		}
	}
	now := time.Now().UTC().Truncate(resolution)
	s.reset(now)
	tick := func() {
		now = now.Add(resolution)
		s.tick(t.Context(), now)
	}
	run := func() context.Context {
		t.Helper()
		tick()
		select {
		case ctx := <-started:
			ex, ok := ExecutionFrom(ctx)
			if !ok || ex.ScheduledAt != now.UnixMilli() || ctx.Err() != nil {
				t.Fatal("主节点只能执行当前时间槽", ex, ctx.Err())
			}
			return ctx
		case <-time.After(time.Second):
			t.Fatal("主节点未触发任务")
			return nil
		}
	}
	checkLoss := func(ctx context.Context) {
		t.Helper()
		tick()
		if ctx.Err() != context.Canceled {
			t.Fatal("失权时未取消在途任务")
		}
		s.active.Wait()
		tick()
		if s.leadCtx != nil || s.loseLead != nil || s.expiry != nil {
			t.Fatal("从节点仍保留旧主的租约状态")
		}
		if !s.entries[0].next.Equal(now.Add(resolution)) || s.inFlight.Load() != 0 {
			t.Fatal("从节点必须跳过已到期的时间槽")
		}
	}

	takeover := func() {
		t.Helper()
		srv.FastForward(leaderTTL)
		if ok, err := other.lead(t.Context()); err != nil || !ok {
			t.Fatal("新主无法接管", err)
		}
	}

	first := run()
	takeover()
	checkLoss(first)
	if failures != 0 {
		t.Fatal("正常退为从节点不应报告协调错误")
	}

	// 重新当选后应能再次失权，连续协调失败也不得领取或补跑旧任务。
	srv.FastForward(leaderTTL)
	second := run()
	srv.SetError("ERR coordination unavailable")
	checkLoss(second)
	if failures != 2 {
		t.Fatal("每次协调失败都应报告错误", failures)
	}

	// 故障期间无法释放运行租约。等它过期后，恢复的节点只能执行当前时间槽。
	srv.SetError("")
	srv.FastForward(leaderTTL)
	third := run()
	takeover()
	checkLoss(third)
}
