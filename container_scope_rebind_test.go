package framework

import (
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type reboundScopedResource struct {
	closed atomic.Int32
}

func (resource *reboundScopedResource) Close() error {
	resource.closed.Add(1)
	return nil
}

func TestScopedInvalidatedBuildSharesFailureWithoutInstance(t *testing.T) {
	for _, test := range []struct {
		name       string
		invalidate func(*Container)
	}{
		{"删除", func(container *Container) { container.Delete("resource") }},
		{"替换为显式实例", func(container *Container) { container.Instance("resource", "replacement") }},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				container := NewContainer()
				scope := container.NewScope()
				resource := &reboundScopedResource{}
				entered, release := make(chan struct{}), make(chan struct{})
				container.BindScoped("resource", func() interface{} {
					close(entered)
					<-release
					return resource
				})
				type result struct {
					value any
					err   error
				}
				resolve := func(ch chan<- result) {
					value, err := scope.Make("resource")
					ch <- result{value, err}
				}
				builder, waiter := make(chan result, 1), make(chan result, 1)
				go resolve(builder)
				<-entered
				go resolve(waiter)
				// 构建者仍在工厂内，等待者已加入同一次构建，此时才改变代际。
				synctest.Wait()
				test.invalidate(container)
				close(release)
				built, waited := <-builder, <-waiter
				if built.err == nil || built.err.Error() != "binding changed while building: resource" || built.err != waited.err {
					t.Errorf("两次解析应收到同一绑定失效错误：构建者 %v，等待者 %v", built.err, waited.err)
				}
				if built.value != nil || waited.value != nil {
					t.Errorf("失效实例不应交给任何解析方：构建者 %v，等待者 %v", built.value, waited.value)
				}
				if resource.closed.Load() != 0 {
					t.Error("失效资源应保留到作用域关闭")
				}
				if err := scope.Close(); err != nil || resource.closed.Load() != 1 {
					t.Fatalf("旧代际的资源应由作用域恰好归还一次：关闭次数 %d，错误 %v", resource.closed.Load(), err)
				}
			})
		})
	}
}

// TestScopedInvalidatedBuildRemainsOwned 验证旧构建失效后仍由作用域负责释放资源。
func TestScopedInvalidatedBuildRemainsOwned(t *testing.T) {
	const waitBudget = 2 * time.Second
	for _, remove := range []bool{false, true} {
		name := "重绑定"
		if remove {
			name = "删除"
		}
		t.Run(name, func(t *testing.T) {
			container := NewContainer()
			oldResource, newResource := &reboundScopedResource{}, &reboundScopedResource{}
			entered, release := make(chan struct{}), make(chan struct{})
			container.BindScoped("resource", func() interface{} {
				close(entered)
				<-release
				return oldResource
			})
			scope := container.NewScope()
			finished := make(chan error, 1)
			go func() { _, err := scope.Make("resource"); finished <- err }()
			select {
			case <-entered:
			case <-time.After(waitBudget):
				close(release)
				t.Fatal("工厂未开始构建")
			}
			if remove {
				container.Delete("resource")
			}
			container.BindScoped("resource", func() interface{} { return newResource })
			replacement := make(chan error, 1)
			go func() {
				value, err := scope.Make("resource")
				if err == nil && value != newResource {
					err = fmt.Errorf("新调用解析到了旧资源: %v", value)
				}
				replacement <- err
			}()
			select {
			case err := <-replacement:
				if err != nil {
					close(release)
					t.Fatal(err)
				}
			case <-time.After(waitBudget):
				close(release)
				t.Fatal("新代际错误等待尚未完成的旧工厂")
			}
			close(release)
			select {
			case err := <-finished:
				if err == nil {
					t.Fatal("旧构建未报告绑定失效")
				}
			case <-time.After(waitBudget):
				t.Fatal("旧构建未返回")
			}
			value, err := scope.Make("resource")
			if err != nil || value != newResource || newResource.closed.Load() != 0 {
				t.Fatalf("新绑定受到旧构建影响: value=%v err=%v", value, err)
			}
			for attempt := 0; attempt < 2; attempt++ {
				if err := scope.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if oldResource.closed.Load() != 1 || newResource.closed.Load() != 1 {
				t.Fatalf("作用域资源未恰好释放一次: old=%d new=%d", oldResource.closed.Load(), newResource.closed.Load())
			}
		})
	}
}
