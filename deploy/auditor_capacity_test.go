package deploy

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3"
)

// 正常的并发调用也可能占满执行槽，不能将本次未执行的检查误报为配置错误或超时。
func TestAuditorReportsBusyUntilConcurrentChecksFinish(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	entered := make(chan struct{}, maximumOrphanedChecks+1)
	release := make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	check, err := NewCheck("ready", func(ctx context.Context, _ *framework.App) Result {
		entered <- struct{}{}
		select {
		case <-release:
			return pass("ok")
		case <-ctx.Done():
			return fail("cancelled")
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	auditor, err := NewAuditor(check)
	if err != nil {
		t.Fatal(err)
	}
	running := make(chan Report, maximumOrphanedChecks)
	for i := 0; i < maximumOrphanedChecks; i++ {
		go func() { running <- auditor.Run(ctx, nil) }()
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	full := auditor.Run(ctx, nil)
	if len(full.Results) != 1 || full.Results[0].Name != "ready" || full.Results[0].Level != LevelBusy || !full.Failed(false) || !full.Failed(true) {
		t.Fatalf("未执行的检查应可重试且阻断所有模式: %#v", full)
	}
	select {
	case <-entered:
		t.Fatal("槽位耗尽时不应开始检查")
	default:
	}
	resume()
	for i := 0; i < maximumOrphanedChecks; i++ {
		if report := <-running; report.Failed(false) {
			t.Fatalf("正常运行的检查受影响: %#v", report)
		}
	}
	if retry := auditor.Run(ctx, nil); retry.Failed(false) {
		t.Fatalf("容量恢复后应允许重试: %#v", retry)
	}
}
