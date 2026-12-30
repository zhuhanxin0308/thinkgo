package framework

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type blockingScopedCloseProbe struct {
	entered chan struct{}
	release chan struct{}
	closed  atomic.Int32
	once    sync.Once
}

func (probe *blockingScopedCloseProbe) Close() error {
	probe.closed.Add(1)
	probe.once.Do(func() { close(probe.entered) })
	<-probe.release
	return nil
}

type signalingScopedCloseProbe struct {
	closed chan struct{}
	count  atomic.Int32
	once   sync.Once
}

type panickingScopedCloseProbe struct{}

func (*panickingScopedCloseProbe) Close() error {
	panic("scoped closer panic")
}

func (probe *signalingScopedCloseProbe) Close() error {
	probe.count.Add(1)
	probe.once.Do(func() { close(probe.closed) })
	return nil
}

// TestContainerScopeCloseContextContinuesAfterBlockedCloser 验证 Scoped 服务严格按逆序关闭，
// 一个不合作的旧 Closer 不会阻止调用方按截止时间返回，但它真实结束前不得启动下一项。
func TestContainerScopeCloseContextContinuesAfterBlockedCloser(t *testing.T) {
	container := NewContainer()
	following := &signalingScopedCloseProbe{closed: make(chan struct{})}
	blocking := &blockingScopedCloseProbe{entered: make(chan struct{}), release: make(chan struct{})}
	container.BindScoped("close.following", func() interface{} { return following })
	container.BindScoped("close.blocking", func() interface{} { return blocking })
	scope := container.NewScope()
	if _, err := scope.Make("close.following"); err != nil {
		t.Fatalf("构建后续 Scoped 服务失败: %v", err)
	}
	if _, err := scope.Make("close.blocking"); err != nil {
		t.Fatalf("构建阻塞 Scoped 服务失败: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := scope.CloseContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
		close(blocking.release)
		t.Fatalf("有界关闭应返回 DeadlineExceeded，实际为 %v", err)
	}
	select {
	case <-blocking.entered:
	default:
		close(blocking.release)
		t.Fatal("逆序首个阻塞 Closer 未启动")
	}
	select {
	case <-following.closed:
		close(blocking.release)
		t.Fatal("阻塞 Closer 真实返回前不得关闭后续 Scoped 服务")
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := scope.Make("close.following"); !errors.Is(err, ErrContainerScopeClosed) {
		close(blocking.release)
		t.Fatalf("关闭开始后作用域必须拒绝解析，实际为 %v", err)
	}

	close(blocking.release)
	select {
	case <-following.closed:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("阻塞 Closer 返回后未继续关闭后续 Scoped 服务")
	}
	if err := scope.Close(); err != nil {
		t.Fatalf("释放阻塞资源后完整关闭失败: %v", err)
	}
	if blocking.closed.Load() != 1 || following.count.Load() != 1 {
		t.Fatalf("Scoped 服务必须各关闭一次: blocking=%d following=%d", blocking.closed.Load(), following.count.Load())
	}
}

// TestContainerScopeCloseContextRejectsNil 验证作用域有界关闭不接受 nil 上下文。
func TestContainerScopeCloseContextRejectsNil(t *testing.T) {
	scope := NewContainer().NewScope()
	var nilContext context.Context
	if err := scope.CloseContext(nilContext); !errors.Is(err, ErrInvalidContainerScopeContext) {
		t.Fatalf("nil 关闭上下文应返回稳定错误，实际为 %v", err)
	}
	if err := scope.Close(); err != nil {
		t.Fatalf("nil 上下文失败后仍应允许正常关闭: %v", err)
	}
}

// TestCanceledContainerCloseRejectsResolutionBeforeReturn 验证调用前已取消时
// 作用域仍会先同步进入 closing，不能在返回取消错误后短暂解析新服务。
func TestCanceledContainerCloseRejectsResolutionBeforeReturn(t *testing.T) {
	container := NewContainer()
	blocking := &blockingScopedCloseProbe{entered: make(chan struct{}), release: make(chan struct{})}
	container.BindScoped("canceled.blocking", func() interface{} { return blocking })
	scope := container.NewScope()
	if _, err := scope.Make("canceled.blocking"); err != nil {
		t.Fatalf("构建已取消关闭服务失败: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := scope.CloseContext(ctx); !errors.Is(err, context.Canceled) {
		close(blocking.release)
		t.Fatalf("已取消作用域关闭应返回 Canceled，实际为 %v", err)
	}
	if _, err := scope.Make("canceled.blocking"); !errors.Is(err, ErrContainerScopeClosed) {
		close(blocking.release)
		t.Fatalf("已取消关闭返回前必须拒绝作用域解析，实际为 %v", err)
	}
	close(blocking.release)
	if err := scope.Close(); err != nil {
		t.Fatalf("后台作用域关闭最终完成失败: %v", err)
	}
}

// TestContainerScopeCloseConvertsCloserPanicAndContinues 验证 Scoped Closer panic
// 不会击穿后台关闭协程或悬挂 closeDone，后续资源仍会被关闭。
func TestContainerScopeCloseConvertsCloserPanicAndContinues(t *testing.T) {
	container := NewContainer()
	following := &signalingScopedCloseProbe{closed: make(chan struct{})}
	panicking := &panickingScopedCloseProbe{}
	container.BindScoped("panic.following", func() interface{} { return following })
	container.BindScoped("panic.current", func() interface{} { return panicking })
	scope := container.NewScope()
	if _, err := scope.Make("panic.following"); err != nil {
		t.Fatalf("构建 panic 后续服务失败: %v", err)
	}
	if _, err := scope.Make("panic.current"); err != nil {
		t.Fatalf("构建 panic 服务失败: %v", err)
	}
	closeErr := scope.Close()
	if closeErr == nil || !strings.Contains(closeErr.Error(), "scoped closer panic") {
		t.Fatalf("Scoped Closer panic 应转换为关闭错误，实际为 %v", closeErr)
	}
	select {
	case <-following.closed:
	default:
		t.Fatal("Scoped Closer panic 后续资源未继续关闭")
	}
	if repeated := scope.Close(); repeated == nil || repeated.Error() != closeErr.Error() {
		t.Fatalf("重复 Close 应返回稳定结果: first=%v repeated=%v", closeErr, repeated)
	}
}

func TestContainerScopeDrainsAdmittedResolutions(t *testing.T) {
	for _, entry := range []string{"Make", "MakeContext", "保留的注入容器", "Singleton"} {
		t.Run(entry, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				container := NewContainer()
				scope := container.NewScope()
				resolve := scope.Make
				switch entry {
				case "MakeContext":
					resolve = func(name string, params ...any) (any, error) {
						return scope.MakeContext(t.Context(), name, params...)
					}
				case "保留的注入容器":
					container.BindFactory("resolver", func(current *Container) any { return current })
					resolve = scope.Get("resolver").(*Container).Make
				}
				entered, release := make(chan struct{}), make(chan struct{})
				product := &signalingScopedCloseProbe{closed: make(chan struct{})}
				bind := container.BindFactory
				if entry == "Singleton" {
					bind = container.Bind
				}
				bind("slow", func() any {
					close(entered)
					<-release
					return product
				})
				finished := make(chan error, 1)
				go func() {
					got, err := resolve("slow")
					if err == nil && got != product {
						err = errors.New("解析未返回工厂实例")
					}
					finished <- err
				}()
				<-entered
				if !scope.HasRequestScopedResources() {
					t.Error("在途解析需要由完整关闭流程等待")
				}
				if closed, err := scope.CloseIfIdle(); closed || err != nil {
					t.Errorf("在途解析误报空闲: closed=%v err=%v", closed, err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				if err := scope.CloseContext(ctx); !errors.Is(err, context.Canceled) {
					t.Errorf("应允许调用方取消等待: %v", err)
				}
				if _, err := resolve("unknown"); !errors.Is(err, ErrContainerScopeClosed) {
					t.Errorf("关闭开始后仍准入新解析: %v", err)
				}
				closeDone := make(chan error, 1)
				go func() { closeDone <- scope.Close() }()
				synctest.Wait()
				if len(closeDone) != 0 {
					t.Error("工厂返回前作用域已报告关闭完成")
				}
				close(release)
				if err := <-finished; err != nil {
					t.Errorf("已准入的解析失败: %v", err)
				}
				if err := <-closeDone; err != nil || product.count.Load() != 0 {
					t.Errorf("关闭改变了产物所有权: err=%v closed=%d", err, product.count.Load())
				}
			})
		})
	}
}

func TestContainerFactoryCanBoundWaitForItsOwnScope(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		container := NewContainer()
		scope := container.NewScope()
		container.BindFactory("self", func() (any, error) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			return nil, scope.CloseContext(ctx)
		})
		if _, err := scope.Make("self"); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("工厂在自身作用域中应能以截止时间结束关闭等待: %v", err)
		}
		if err := scope.Close(); err != nil {
			t.Fatalf("工厂返回后仍未完成关闭: %v", err)
		}
	})
}

func TestContainerScopeClosesAfterAdmittedBindingLookup(t *testing.T) {
	container := NewContainer()
	resource := &signalingScopedCloseProbe{closed: make(chan struct{})}
	container.BindScoped("late", func() any { return resource })
	scope := container.NewScope()
	global := container.sharedState()
	global.lock.Lock()
	// 写锁使准入后的解析停在绑定查找之前，工厂只能在测试主动解锁后启动。
	result := make(chan error, 1)
	go func() {
		_, err := scope.Make("late")
		result <- err
	}()
	watchdog := time.NewTimer(time.Second)
	defer watchdog.Stop()
	for !scope.HasRequestScopedResources() {
		select {
		case <-watchdog.C:
			global.lock.Unlock()
			<-result
			t.Fatal("查找绑定前尚未登记解析")
		default:
			runtime.Gosched()
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := scope.CloseContext(ctx)
	global.lock.Unlock()
	if !errors.Is(err, context.Canceled) {
		t.Errorf("关闭没有等待已准入的解析: %v", err)
	}
	if err := <-result; err != nil {
		t.Errorf("关闭截断了已准入的 Scoped 构建: %v", err)
	}
	if err := scope.Close(); err != nil || resource.count.Load() != 1 {
		t.Errorf("遗漏准入后才创建的资源: err=%v closed=%d", err, resource.count.Load())
	}
}

func TestContainerScopePreservesScopedDependencyUntilFactoryExits(t *testing.T) {
	factoryErr := errors.New("工厂失败")
	for _, exit := range []string{"error", "panic", "Goexit"} {
		t.Run(exit, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				container := NewContainer()
				dependency := &signalingScopedCloseProbe{closed: make(chan struct{})}
				container.BindScoped("dependency", func() any { return dependency })
				entered, release := make(chan struct{}), make(chan struct{})
				container.BindFactory("worker", func(current *Container) (any, error) {
					if _, err := current.Make("dependency"); err != nil {
						return nil, err
					}
					close(entered)
					<-release
					switch exit {
					case "panic":
						panic("工厂异常")
					case "Goexit":
						runtime.Goexit()
					}
					return nil, factoryErr
				})
				scope := container.NewScope()
				var makeErr error
				exited := make(chan struct{})
				go func() {
					defer close(exited)
					_, makeErr = scope.Make("worker")
				}()
				<-entered
				closed := make(chan error, 1)
				go func() { closed <- scope.Close() }()
				synctest.Wait()
				if dependency.count.Load() != 0 {
					t.Error("工厂仍在使用的 Scoped 依赖被提前关闭")
				}
				close(release)
				<-exited
				if exit == "error" && !errors.Is(makeErr, factoryErr) ||
					exit == "panic" && (makeErr == nil || !strings.Contains(makeErr.Error(), "工厂异常")) {
					t.Errorf("工厂退出原因被覆盖: %v", makeErr)
				}
				if err := <-closed; err != nil || dependency.count.Load() != 1 {
					t.Errorf("工厂退出后应关闭依赖一次: err=%v closed=%d", err, dependency.count.Load())
				}
			})
		})
	}
}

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
