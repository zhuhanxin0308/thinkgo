package framework

import (
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// 工厂报错时没有移交服务。共享构建的两位调用方应获得同一错误，下一次解析仍能重试。
func TestContainerFactoryFailureDoesNotTransferPartialService(t *testing.T) {
	for _, lifecycle := range []struct {
		name string
		bind func(*Container, string, any)
	}{
		{"factory", (*Container).BindFactory},
		{"singleton", (*Container).Bind},
		{"scoped", (*Container).BindScoped},
	} {
		for _, signature := range []string{"直接调用", "反射调用"} {
			t.Run(lifecycle.name+"/"+signature, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					container := NewContainer()
					scope := container.NewScope()
					cause := errors.New("服务初始化失败")
					partial, ready := &reboundScopedResource{}, &reboundScopedResource{}
					fail := true
					release := make(chan struct{})
					var calls atomic.Int32
					build := func() (*reboundScopedResource, error) {
						calls.Add(1)
						if fail {
							<-release
							return partial, cause
						}
						return ready, nil
					}
					if signature == "直接调用" {
						lifecycle.bind(container, "resource", func() (any, error) { return build() })
					} else {
						lifecycle.bind(container, "resource", build)
					}
					type result struct {
						value any
						err   error
					}
					resolved := make(chan result, 2)
					resolve := func() {
						value, err := scope.Make("resource")
						resolved <- result{value, err}
					}
					go resolve()
					synctest.Wait()
					go resolve()
					// 释放工厂前，单例和作用域的第二位调用方已加入同一次构建。
					synctest.Wait()
					close(release)
					first, second := <-resolved, <-resolved
					if first.value != nil || second.value != nil || !errors.Is(first.err, cause) || !errors.Is(second.err, cause) {
						t.Errorf("工厂失败应保留原因且不移交半成品：%+v，%+v", first, second)
					}
					if lifecycle.name == "factory" {
						if calls.Load() != 2 {
							t.Errorf("两个瞬时服务解析应各自构建一次，实际 %d 次", calls.Load())
						}
					} else if calls.Load() != 1 || first.err != second.err {
						t.Errorf("共享构建应只执行一次并发布同一个错误：%d，%v，%v", calls.Load(), first.err, second.err)
					}
					fail = false
					if value, err := scope.Make("resource"); value != ready || err != nil {
						t.Fatalf("工厂出错后重试失败：%v，%v", value, err)
					}
					if err := scope.Close(); err != nil || partial.closed.Load() != 0 {
						t.Fatalf("作用域不得接管工厂报错时的资源：关闭 %d 次，错误 %v", partial.closed.Load(), err)
					}
					var wantClose int32
					if lifecycle.name == "scoped" {
						wantClose = 1
					}
					if ready.closed.Load() != wantClose {
						t.Errorf("成功交付的资源关闭 %d 次，预期 %d 次", ready.closed.Load(), wantClose)
					}
				})
			})
		}
	}
}
