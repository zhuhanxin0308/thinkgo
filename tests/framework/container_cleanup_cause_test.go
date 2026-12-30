package framework_test

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"runtime"
	"sync/atomic"
	"testing"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
	httpcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/cleanup"
)

type mixedCleanupService struct {
	entered   chan struct{}
	operation error
	fallback  error
	exit      bool
	calls     atomic.Int32
}

func (service *mixedCleanupService) Make(string, ...interface{}) (interface{}, error) {
	return service, nil
}
func (service *mixedCleanupService) CloseContext(ctx context.Context) error {
	close(service.entered)
	<-ctx.Done()
	return fmt.Errorf("资源关闭: %w", errors.Join(fmt.Errorf("等待结束: %w", ctx.Err()), service.operation))
}
func (service *mixedCleanupService) Close() error {
	service.calls.Add(1)
	if service.exit {
		runtime.Goexit()
	}
	return service.fallback
}

// 同一个关闭器在请求或手工作用域中都应保留独立故障，纯等待取消不应进入最终结果。
func TestScopeAndRequestKeepIndependentCloseFailures(t *testing.T) {
	for _, owner := range []string{"scope", "request"} {
		for _, scenario := range []string{"纯取消", "刷盘失败", "归还也失败", "归还异常退出"} {
			t.Run(owner+"/"+scenario, func(t *testing.T) {
				service := &mixedCleanupService{entered: make(chan struct{})}
				if scenario != "纯取消" {
					service.operation = errors.New("缓冲区刷盘失败")
				}
				if scenario == "归还也失败" {
					service.fallback = errors.New("归还连接失败")
				}
				service.exit = scenario == "归还异常退出"
				var start func(context.Context) error
				var finish func() error
				if owner == "scope" {
					container := framework.NewContainer()
					container.BindScoped("resource", func() *mixedCleanupService { return service })
					scope := container.NewScope()
					if _, err := scope.Make("resource"); err != nil {
						t.Fatal(err)
					}
					start, finish = scope.CloseContext, scope.Close
				} else {
					request, err := httpcontext.NewRequest(httptest.NewRequest("GET", "/", nil), httpcontext.WithServiceScope(service, service))
					if err != nil {
						t.Fatal(err)
					}
					start, finish = request.CleanupContext, request.Cleanup
				}
				wait, cancel := context.WithCancel(t.Context())
				done := make(chan struct{})
				go func() { defer close(done); _ = start(wait) }()
				<-service.entered
				cancel()
				<-done
				err := finish()
				if errors.Is(err, context.Canceled) || (service.operation == nil) != (err == nil) ||
					service.operation != nil && !errors.Is(err, service.operation) || service.fallback != nil && !errors.Is(err, service.fallback) {
					t.Fatalf("最终关闭诊断丢失或被等待取消污染: %v", err)
				}
				if service.exit && !errors.Is(err, cleanup.ErrAborted) {
					t.Fatal("未保留归还中的异常退出")
				}
				if repeat := finish(); repeat != err || service.calls.Load() != 1 {
					t.Fatalf("重复关闭没有共享同一最终结果: %v，归还 %d 次", repeat, service.calls.Load())
				}
			})
		}
	}
}
