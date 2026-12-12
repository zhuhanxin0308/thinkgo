package context

import (
	stdcontext "context"
	"errors"
	"runtime"
	"slices"
	"testing"
	"testing/synctest"
)

// 发起清理后，外部等待者必须等解析器退出，再等按绑定逆序归还的最后一个资源结束。
func TestStartCleanupInsideResolver(t *testing.T) {
	resolverPanic := errors.New("解析器故障")
	for _, exit := range []string{"return", "panic", "goexit"} {
		t.Run(exit, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				request := MustNewRequest(nil)
				ready, releaseResolver := make(chan struct{}), make(chan struct{})
				closed := make(chan error, 1)
				var order []string
				lastErr := errors.New("原始作用域关闭失败")
				origin := &exitingRequestScope{close: func() error {
					order = append(order, "origin")
					return lastErr
				}}
				target := &requestServiceScopeProbe{
					name: "target", order: &order,
					start: make(chan struct{}), finish: make(chan struct{}),
				}
				resolver := requestResolverFunc(func(string, ...any) (any, error) {
					if err := WithServiceScope(target, target)(request); err != nil {
						t.Error(err)
					}
					request.StartCleanup()
					close(ready)
					<-releaseResolver
					switch exit {
					case "panic":
						panic(resolverPanic)
					case "goexit":
						runtime.Goexit()
					}
					return "resolved", nil
				})
				if err := WithServiceScope(resolver, origin)(request); err != nil {
					t.Fatal(err)
				}
				exited := make(chan any, 1)
				go func() {
					defer func() { exited <- recover() }()
					if value, err := request.Make("origin"); err != nil || value != "resolved" {
						t.Errorf("已准入的解析未正常返回：%v，%v", value, err)
					}
				}()
				select {
				case <-ready:
				case <-exited:
					t.Fatal("解析器没有完成清理申请")
				}
				request.StartCleanup()
				if _, err := request.Make("late"); !errors.Is(err, ErrRequestCleaned) {
					t.Errorf("申请清理后仍能准入新解析：%v", err)
				}
				if err := WithServiceScope(origin, origin)(request); !errors.Is(err, ErrRequestCleaned) {
					t.Errorf("申请清理后仍能重绑作用域：%v", err)
				}
				if _, err := request.File("late"); !errors.Is(err, ErrRequestCleaned) {
					t.Errorf("申请清理后仍能解析文件：%v", err)
				}
				ctx, cancel := stdcontext.WithCancel(stdcontext.Background())
				cancel()
				if err := request.CleanupContext(ctx); !errors.Is(err, stdcontext.Canceled) {
					t.Errorf("单个等待者取消时返回了 %v", err)
				}
				go func() { closed <- request.Cleanup() }()
				synctest.Wait()
				if len(order) != 0 {
					t.Fatalf("解析器退出前已关闭资源：%v", order)
				}
				close(releaseResolver)
				var wantPanic any
				if exit == "panic" {
					wantPanic = resolverPanic
				}
				if recovered := <-exited; recovered != wantPanic {
					t.Fatalf("清理改变了解析器的退出原因：%v", recovered)
				}
				<-target.start
				select {
				case result := <-closed:
					t.Fatalf("资源仍在关闭时外部等待已结束：%v", result)
				default:
				}
				close(target.finish)
				result := <-closed
				request.StartCleanup()
				if !errors.Is(result, lastErr) || request.Cleanup() != result || !slices.Equal(order, []string{"target", "origin"}) {
					t.Fatalf("重复清理的顺序或最终错误不一致：%v，%v", order, result)
				}
			})
		})
	}
}

// 已有同步清理正在执行受信空闲探针时，新申请不能加入该同步等待。
func TestStartCleanupDuringSynchronousCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scope := &untrustedIdleServiceScope{idleEntered: make(chan struct{}), idleRelease: make(chan struct{})}
		request := MustNewRequest(nil, WithTrustedIdleServiceScope(scope, scope))
		finished := make(chan error, 1)
		go func() { finished <- request.Cleanup() }()
		<-scope.idleEntered
		request.StartCleanup()
		close(scope.idleRelease)
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
	})
}

// 单独发起清理也不能执行同步空闲探针；HTTP 宿主须能为仍在关闭的作用域启用截止时间。
func TestStartCleanupSupervisesTrustedScope(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		scope := &requestIdleScopeProbe{requestServiceScopeProbe{
			start: make(chan struct{}), finish: make(chan struct{}),
		}}
		request := MustNewRequest(nil, WithTrustedIdleServiceScope(scope, scope))
		request.StartCleanup()
		<-scope.start
		if !request.CleanupRequiresSupervisor() {
			t.Error("作用域尚未关闭，HTTP 宿主必须监督清理")
		}
		ctx, cancel := stdcontext.WithCancel(stdcontext.Background())
		cancel()
		if err := request.CleanupContext(ctx); !errors.Is(err, stdcontext.Canceled) {
			t.Errorf("其他等待者不能独立取消：%v", err)
		}
		request.StartCleanup()
		close(scope.finish)
		if err := request.Cleanup(); err != nil || scope.closed.Load() != 1 {
			t.Fatalf("作用域未完成唯一一次关闭：%v，%d", err, scope.closed.Load())
		}
	})
}

func TestStartCleanupNilAndZeroRequest(t *testing.T) {
	var request *Request
	request.StartCleanup()
	request = new(Request)
	request.StartCleanup()
	if err := request.Cleanup(); err != nil {
		t.Fatal(err)
	}
}
