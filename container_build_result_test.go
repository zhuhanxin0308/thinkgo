package framework

import (
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

type containerResolutionResult struct {
	value any
	err   error
}

// 两代单例同时构建时，旧调用共享旧实例，旧构建结束也不能发布实例或移除新构建。
func TestContainerSingletonWaitersStayWithTheirBinding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		container := NewContainer()
		oldResource, newResource := &reboundScopedResource{}, &reboundScopedResource{}
		resolve := func(result chan<- containerResolutionResult) {
			value, err := container.Make("resource")
			result <- containerResolutionResult{value, err}
		}
		oldRelease, newRelease := make(chan struct{}), make(chan struct{})
		oldResults, newResults := make(chan containerResolutionResult, 2), make(chan containerResolutionResult, 2)
		var oldCalls, newCalls atomic.Int32
		container.Bind("resource", func() any {
			oldCalls.Add(1)
			<-oldRelease
			return oldResource
		})
		go resolve(oldResults)
		synctest.Wait()
		go resolve(oldResults)
		synctest.Wait()
		container.Bind("resource", func() any {
			newCalls.Add(1)
			<-newRelease
			return newResource
		})
		go resolve(newResults)
		synctest.Wait()
		close(oldRelease)
		for range 2 {
			result := <-oldResults
			if result.value != oldResource || result.err != nil {
				t.Errorf("旧单例构建者和等待者应取得同一成功结果：%+v", result)
			}
		}
		if value, found := container.LookupInstance("resource"); found {
			t.Errorf("新单例尚未完成却发布了实例：%v", value)
		}
		go resolve(newResults)
		synctest.Wait()
		close(newRelease)
		for range 2 {
			result := <-newResults
			if result.value != newResource || result.err != nil {
				t.Errorf("新单例构建者和等待者应取得同一成功结果：%+v", result)
			}
		}
		if value, found := container.LookupInstance("resource"); !found || value != newResource || oldCalls.Load() != 1 || newCalls.Load() != 1 {
			t.Fatalf("两代构建次数或缓存错误：旧 %d，新 %d，缓存 %v", oldCalls.Load(), newCalls.Load(), value)
		}
		if oldResource.closed.Load() != 0 || newResource.closed.Load() != 0 {
			t.Fatal("绑定变更关闭了已经交付的共享实例")
		}
	})
}

// 普通工厂成功后向本次调用移交资源，删除和各种替换都不改变资源所有权。
func TestContainerFactoryTransfersResourceAcrossMutation(t *testing.T) {
	for _, replacement := range []struct {
		name   string
		bind   func(*Container, string, any)
		shared bool
	}{
		{"删除", nil, false},
		{"新工厂", (*Container).BindFactory, false},
		{"新单例", (*Container).Bind, false},
		{"新作用域", (*Container).BindScoped, false},
		{"同一资源也绑定为显式实例", (*Container).Instance, true},
	} {
		t.Run(replacement.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				container := NewContainer()
				scope := container.NewScope()
				created := make(chan *reboundScopedResource)
				release := make(chan struct{})
				container.BindFactory("resource", func() any {
					resource := &reboundScopedResource{}
					created <- resource
					<-release
					return resource
				})
				finished := make(chan containerResolutionResult, 1)
				go func() {
					value, err := scope.MakeContext(t.Context(), "resource")
					finished <- containerResolutionResult{value, err}
				}()
				resource := <-created
				var next any = "new"
				if replacement.shared {
					next = resource
				}
				if replacement.bind == nil {
					container.Delete("resource")
				} else {
					replacement.bind(container, "resource", next)
				}
				close(release)
				result := <-finished
				if result.err != nil || result.value != resource {
					t.Fatalf("工厂未向原调用方移交成功产物：%+v", result)
				}
				current, err := scope.Make("resource")
				if replacement.bind == nil {
					if current != nil || !errors.Is(err, ErrServiceNotBound) {
						t.Fatalf("已删除的工厂被重新发布：%v，%v", current, err)
					}
				} else if err != nil || current != next {
					t.Fatalf("新调用无法解析替换后的服务：%v，%v", current, err)
				}
				if err := scope.Close(); err != nil || resource.closed.Load() != 0 {
					t.Fatalf("作用域接管了普通工厂的产物：关闭 %d 次，错误 %v", resource.closed.Load(), err)
				}
				if err := result.value.(*reboundScopedResource).Close(); err != nil || resource.closed.Load() != 1 {
					t.Fatalf("原调用方未能恰好关闭资源一次：关闭 %d 次，错误 %v", resource.closed.Load(), err)
				}
			})
		})
	}
}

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
