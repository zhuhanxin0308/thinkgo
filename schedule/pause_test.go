package schedule

import (
	"context"
	"testing"
	"time"
)

func TestPauseLeavesActiveJobAndResumes(t *testing.T) {
	started := make(chan struct{}, 1)
	finish := make(chan struct{})
	s, err := New(regular("long", func(ctx context.Context) error {
		started <- struct{}{}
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
	if err = s.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = s.Resume(t.Context()); err == nil {
		t.Fatal("重复启动调度循环")
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("没有触发任务")
	}
	if err := s.Pause(); err != nil {
		t.Fatal(err)
	}
	if err = s.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
		t.Fatal("禁止重叠的任务被重新提交")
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
