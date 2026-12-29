package schedule

import (
	"context"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"testing"
	"time"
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
	started, canceled := make(chan struct{}), make(chan struct{})
	s, err := New(regular("lease", func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		close(canceled)
		return ctx.Err()
	}))
	if err != nil {
		t.Fatal(err)
	}
	s.Cluster, err = NewCluster(client, "check")
	if err != nil {
		t.Fatal(err)
	}
	other, _ := NewCluster(client, "check")
	now := time.Now().UTC()
	s.reset(now.Add(-time.Second))
	s.tick(t.Context(), now)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("未触发")
	}
	srv.FastForward(leaderTTL + time.Second)
	if ok, err := other.lead(t.Context()); err != nil || !ok {
		t.Fatal("新主无法接管", err)
	}
	s.tick(t.Context(), now.Add(time.Second))
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("旧主任务未收到取消信号")
	}
	s.active.Wait()
}
