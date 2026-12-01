package cleanup

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
)

type reviewCloseDiagnostic struct{ classify func() }

func (reviewCloseDiagnostic) Error() string { return "写回队列已关闭" }
func (failure reviewCloseDiagnostic) Is(error) bool {
	failure.classify()
	return false
}

// 已确认等待取消后，诊断分类本身异常退出也不能跳过当前资源的物理归还。
func TestReviewCloseSurvivesDiagnosticExit(t *testing.T) {
	for _, tc := range []struct {
		name string
		exit func()
	}{{"panic", func() { panic("诊断组件已关闭") }}, {"Goexit", runtime.Goexit}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			flush := errors.New("先前刷盘失败")
			first := errors.Join(ctx.Err(), flush, reviewCloseDiagnostic{tc.exit})
			var result error
			closed := 0
			done := make(chan struct{})
			go func() {
				defer close(done)
				CloseContext(&result, "关闭资源", ctx, closeWaitProbe{first, func() error {
					closed++
					panic("归还失败")
				}})
			}()
			<-done
			if closed != 1 || !errors.Is(result, flush) || !strings.Contains(result.Error(), "归还失败") ||
				(tc.name == "Goexit" && !errors.Is(result, ErrAborted)) ||
				(tc.name == "panic" && !strings.Contains(result.Error(), "诊断组件已关闭")) {
				t.Fatalf("等待取消已确认，但实际归还 %d 次，最终结果 %v", closed, result)
			}
		})
	}
}
