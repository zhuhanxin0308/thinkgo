package otlp

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime/pprof"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
	"go.opentelemetry.io/otel"
)

// 隔离 SDK 的全局故障回调和批处理工作协程，让创建截止已过、应用拒绝绑定的交错可以实际观察。
func TestOTLPRollbackStopsBatchAfterCreationDeadline(t *testing.T) {
	const child = "THINKGO_OTLP_ROLLBACK_TEST_CHILD"
	if os.Getenv(child) != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestOTLPRollbackStopsBatchAfterCreationDeadline$", "-test.timeout=10s")
		cmd.Env = append(os.Environ(), child+"=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("OTLP 回滚子进程失败: %v\n%s", err, output)
		}
		return
	}
	synctest.Test(t, testRollbackAfterCreationDeadline)
}

func testRollbackAfterCreationDeadline(t *testing.T) {
	app, config := telemetryProviderTestApp(t)
	values := enabledTelemetryValues()
	const creationBudget = time.Millisecond
	values["timeout_ms"] = int(creationBudget.Milliseconds())
	if err := config.Set("telemetry", values); err != nil {
		t.Fatal(err)
	}
	// 仅在 exporter 创建后的资源探测中推进虚拟时间，再关闭应用使最终容器绑定失败。
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "缺少等号")
	var detected atomic.Bool
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(error) {
		if detected.CompareAndSwap(false, true) {
			synctest.Sleep(2 * creationBudget)
			if err := app.Close(); err != nil {
				t.Error(err)
			}
		}
	}))
	provider := NewProvider()
	err := provider.Initialize(app)
	if !detected.Load() || !errors.Is(err, framework.ErrApplicationClosed) || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("回滚应保留绑定失败，不能把已过期的创建期限用于关闭：%v", err)
	}
	if err := provider.Shutdown(app); err != nil {
		t.Error(err)
	}
	var stacks bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&stacks, 2); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stacks.String(), "go.opentelemetry.io/otel/sdk/trace.(*batchSpanProcessor).processQueue") ||
		strings.Contains(stacks.String(), "created by go.opentelemetry.io/otel/sdk/trace.NewBatchSpanProcessor") {
		t.Fatal("失败初始化创建的批处理器仍在运行")
	}
}

// 处理器关闭失败必须与初始化原因同时可见，后续公开关停重复返回同一故障且不再关闭。
func TestOTLPRollbackRetainsCleanupFailure(t *testing.T) {
	provider := NewProvider()
	if err := provider.beginInitialization(); err != nil {
		t.Fatal(err)
	}
	bindingErr := framework.ErrApplicationClosed
	cleanupErr := errors.New("处理器关闭失败")
	calls := 0
	err := provider.rollbackInitialization(bindingErr, func(ctx context.Context) error {
		calls++
		deadline, ok := ctx.Deadline()
		if left := time.Until(deadline); !ok || ctx.Err() != nil || left <= 0 || left > providerShutdownTimeout {
			t.Errorf("回滚应获得独立有界的清理时长: %v", left)
		}
		return cleanupErr
	})
	provider.finishInitialization(err)
	if !errors.Is(err, bindingErr) || !errors.Is(err, cleanupErr) {
		t.Fatalf("初始化没有同时保留绑定和清理错误: %v", err)
	}
	for range 2 {
		if err := provider.Shutdown(nil); !errors.Is(err, cleanupErr) || errors.Is(err, bindingErr) {
			t.Fatalf("后续关闭应返回实际的清理结果: %v", err)
		}
	}
	if calls != 1 {
		t.Fatalf("物理回收执行了 %d 次", calls)
	}
}
