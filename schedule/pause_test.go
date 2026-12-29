package schedule

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestPauseLeavesActiveJobAndResumes(t *testing.T) {
	testPauseLeavesActiveJobAndResumes(t, nil)
}

func TestClusterPauseLeavesActiveJobAndResumes(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer client.Close()
	cluster, err := NewCluster(client, "pause")
	if err != nil {
		t.Fatal(err)
	}
	testPauseLeavesActiveJobAndResumes(t, cluster)
}

func testPauseLeavesActiveJobAndResumes(t *testing.T, cluster *Cluster) {
	started := make(chan context.Context, 1)
	finish := make(chan struct{})
	s, err := New(regular("long", func(ctx context.Context) error {
		started <- ctx
		select {
		case <-ctx.Done():
			t.Error("暂停影响在途任务")
		case <-finish:
		}
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	s.Cluster = cluster
	if err = s.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = s.Resume(t.Context()); err == nil {
		t.Fatal("重复启动调度循环")
	}
	var running context.Context
	select {
	case running = <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("没有触发任务")
	}
	if err := s.Pause(); err != nil {
		t.Fatal(err)
	}
	if running.Err() != nil {
		t.Fatal("主动暂停取消了在途任务", running.Err())
	}
	if cluster != nil {
		other, err := NewCluster(cluster.client, cluster.namespace)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := other.lead(t.Context()); err != nil || !ok {
			t.Fatal("主动暂停未释放主租约", err)
		}
		if ok, err := other.claim(t.Context(), "long", time.Now().Add(resolution), token()); err != nil || ok {
			t.Fatal("主动暂停提前释放了在途任务租约", err)
		}
	}
	if err = s.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
		t.Fatal("禁止重叠的任务被重新提交")
	case <-running.Done():
		t.Fatal("恢复后丢失调度权不应取消交接前的任务")
	case <-time.After(1200 * time.Millisecond):
	}
	close(finish)
	if err := s.Pause(); err != nil {
		t.Fatal(err)
	}
	if err := s.Wait(); err != nil {
		t.Fatal(err)
	}
}
