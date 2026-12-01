package cleanup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

type closeWaitProbe struct {
	contextErr error
	physical   func() error
}

func (probe closeWaitProbe) CloseContext(context.Context) error { return probe.contextErr }
func (probe closeWaitProbe) Close() error                       { return probe.physical() }

// 上下文关闭已经成功，或因另一截止独立失败时，重复物理关闭会破坏扩展的资源协议。
func TestContextualCloserRetriesOnlyItsOwnWait(t *testing.T) {
	wait, cancel := context.WithCancel(t.Context())
	cancel()
	for _, first := range []error{nil, context.DeadlineExceeded} {
		var result error
		CloseContext(&result, "资源", wait, closeWaitProbe{first, func() error {
			t.Fatal("已完成或独立失败的 CloseContext 被重试")
			return nil
		}})
		if !errors.Is(result, first) || errors.Is(result, context.Canceled) {
			t.Fatalf("混淆资源截止与外部等待：%v", result)
		}
	}
}

// 错误树中的独立包装应原样保留，后继回收 panic 不能抹掉先前的刷盘或断连诊断。
func TestCloseContextKeepsIndependentBranchesAcrossPanic(t *testing.T) {
	wait, cancel := context.WithCancel(t.Context())
	cancel()
	first := errors.New("上一个资源失败")
	result := first
	CloseContext(&result, "无资源", wait, nil)
	if result != first {
		t.Fatal("空资源改变了已经发布的诊断")
	}
	flush := fmt.Errorf("存储刷新: %w", io.ErrShortWrite)
	disconnected := errors.New("连接中断")
	tree := fmt.Errorf("关闭: %w", errors.Join(fmt.Errorf("等待: %w", wait.Err()), flush, errors.Join(disconnected, wait.Err())))
	CloseContext(&result, "资源", wait, closeWaitProbe{tree, func() error { panic("归还失败") }})
	if !errors.Is(result, first) || !errors.Is(result, flush) || !errors.Is(result, disconnected) ||
		errors.Is(result, context.Canceled) || !strings.Contains(result.Error(), "归还失败") {
		t.Fatalf("组合关闭诊断不完整：%v", result)
	}
}
