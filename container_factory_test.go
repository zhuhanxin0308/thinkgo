package framework

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

var containerScopeAllocationSink *ContainerScope

// TestContainerEmptyScopeAllocationBudget 防止空作用域重新分配空索引表或拆分独占容器的存储。
func TestContainerEmptyScopeAllocationBudget(t *testing.T) {
	container := NewContainer()
	allocations := testing.AllocsPerRun(100, func() {
		scope := container.NewScope()
		if closed, err := scope.CloseIfIdle(); !closed || err != nil {
			panic("空作用域必须同步关闭")
		}
		containerScopeAllocationSink = scope
	})
	containerScopeAllocationSink = nil
	const emptyScopeAllocationBudget = 1
	if allocations > emptyScopeAllocationBudget {
		t.Fatalf("空作用域分配超过预算: got=%g maximum=%d", allocations, emptyScopeAllocationBudget)
	}
}

// TestContainerRequestFactoryArguments 保证同签名自定义工厂保持参数赋值、空值及可变参数语义。
func TestContainerRequestFactoryArguments(t *testing.T) {
	container := NewContainer()
	request := &http.Request{}
	result := new(fwcontext.Request)
	var received *http.Request
	var options []fwcontext.RequestOption
	container.BindFactory("custom.request", func(raw *http.Request, values ...fwcontext.RequestOption) (*fwcontext.Request, error) {
		received, options = raw, values
		return result, nil
	})
	for _, raw := range []interface{}{request, (*http.Request)(nil), nil} {
		value, err := container.Make("custom.request", raw)
		if err != nil || value != result || options == nil || len(options) != 0 {
			t.Fatalf("无可变参数调用语义变化: value=%v options=%v err=%v", value, options, err)
		}
		if raw == request && received != request {
			t.Fatal("原始请求指针未保持")
		}
		if raw != request && received != nil {
			t.Fatal("空请求参数没有按指针零值传递")
		}
	}
	// 未命名函数可以赋值给 RequestOption，不能仅用类型断言错误地拒绝。
	unnamedOption := func(*fwcontext.Request) error { return nil }
	if _, err := container.Make("custom.request", request, unnamedOption, nil); err != nil {
		t.Fatalf("合法的可赋值选项被拒绝: %v", err)
	}
	if len(options) != 2 || options[0] == nil || options[1] != nil {
		t.Fatalf("可变参数顺序或空值变化: %v", options)
	}
	for _, parameters := range [][]interface{}{nil, {"bad"}, {request, "bad"}} {
		if _, err := container.Make("custom.request", parameters...); err == nil {
			t.Fatalf("非法参数必须被拒绝: %v", parameters)
		}
	}
}

// TestContainerRequestFactoryErrors 验证直接调用候选签名仍将显式错误和 panic 转换为解析失败。
func TestContainerRequestFactoryErrors(t *testing.T) {
	want := errors.New("自定义请求工厂失败")
	var nilFactory func(*http.Request, ...fwcontext.RequestOption) (*fwcontext.Request, error)
	cases := []struct {
		name    string
		factory interface{}
		match   string
	}{
		{name: "returned", factory: func(*http.Request, ...fwcontext.RequestOption) (*fwcontext.Request, error) { return nil, want }, match: want.Error()},
		{name: "panic", factory: func(*http.Request, ...fwcontext.RequestOption) (*fwcontext.Request, error) {
			panic("请求构造 panic")
		}, match: "工厂执行 panic"},
		{name: "nil", factory: nilFactory, match: "工厂执行 panic"},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			container := NewContainer()
			container.BindFactory("request", item.factory)
			if _, err := container.Make("request", nil); err == nil || !strings.Contains(err.Error(), item.match) {
				t.Fatalf("工厂错误未保持: %v", err)
			}
		})
	}
}

// TestContainerFactoryContextAndReplacement 验证调用计划不会截断上下文或在重绑定后继续调用旧工厂。
func TestContainerFactoryContextAndReplacement(t *testing.T) {
	container := NewContainer()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	container.BindFactory("contextual", func(current *Container) (interface{}, error) {
		return nil, current.Context().Err()
	})
	if _, err := container.MakeContext(ctx, "contextual"); !errors.Is(err, context.Canceled) {
		t.Fatalf("取消上下文未传入工厂: %v", err)
	}
	var builds atomic.Int32
	container.BindFactory("value", func() interface{} { return builds.Add(1) })
	if _, err := container.Make("value"); err != nil {
		t.Fatal(err)
	}
	container.BindFactory("value", func() (interface{}, error) { return "replacement", nil })
	value, err := container.Make("value")
	if err != nil || value != "replacement" || builds.Load() != 1 {
		t.Fatalf("重绑定没有更换工厂: value=%v builds=%d err=%v", value, builds.Load(), err)
	}
	container.BindFactory("loop", func(current *Container) interface{} { return current.Get("loop") })
	if _, err := container.Make("loop"); err == nil || !strings.Contains(err.Error(), "circular") {
		t.Fatalf("直接调用仍须检测循环依赖: %v", err)
	}
}

// TestContainerReflectedFactoryArgumentContract 保留命名函数、接口参数及返回值的反射回退契约。
func TestContainerReflectedFactoryArgumentContract(t *testing.T) {
	type namedFactory func(*Container, string, ...int) (interface{}, error)
	container := NewContainer()
	container.Instance("prefix", "prefix")
	container.BindFactory("named", namedFactory(func(current *Container, value string, numbers ...int) (interface{}, error) {
		return []interface{}{current.Get("prefix"), value, numbers}, nil
	}))
	value, err := container.Make("named", "value", 1, 2)
	if err != nil || !reflect.DeepEqual(value, []interface{}{"prefix", "value", []int{1, 2}}) {
		t.Fatalf("命名工厂反射回退失败: value=%v err=%v", value, err)
	}
	for _, parameters := range [][]interface{}{nil, {nil}, {"value", "bad"}} {
		if _, err := container.Make("named", parameters...); err == nil {
			t.Fatalf("命名工厂非法参数必须被拒绝: %v", parameters)
		}
	}
}

// TestContainerRequestFactoryWithScopedContext 保持自定义请求 Provider 的容器注入和请求作用域依赖。
func TestContainerRequestFactoryWithScopedContext(t *testing.T) {
	container := NewContainer()
	dependency := new(fwcontext.Request)
	container.BindScoped("dependency", func() interface{} { return dependency })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	container.BindFactory("custom", func(current *Container, raw *http.Request, options ...fwcontext.RequestOption) (*fwcontext.Request, error) {
		if current.Context() != ctx || current.Context().Err() != context.Canceled {
			return nil, errors.New("请求上下文丢失")
		}
		if raw != nil || options == nil || len(options) != 0 {
			return nil, errors.New("请求参数改变")
		}
		value, err := current.Make("dependency")
		if err != nil {
			return nil, err
		}
		return value.(*fwcontext.Request), nil
	})
	scope := container.NewScope()
	defer func() { _ = scope.Close() }()
	value, err := scope.MakeContext(ctx, "custom", nil)
	if err != nil || value != dependency {
		t.Fatalf("注入容器没有保持请求上下文和作用域: value=%v err=%v", value, err)
	}
}

// TestContainerDirectFactoryRespectsBindingLifetimes 验证直接工厂按原生命周期交付在途结果。
func TestContainerDirectFactoryRespectsBindingLifetimes(t *testing.T) {
	for _, lifecycle := range []LifecycleType{Factory, Singleton, Scoped} {
		t.Run(map[LifecycleType]string{Factory: "factory", Singleton: "singleton", Scoped: "scoped"}[lifecycle], func(t *testing.T) {
			container := NewContainer()
			scope := container.NewScope()
			defer func() { _ = scope.Close() }()
			started := make(chan struct{})
			release := make(chan struct{})
			bind := func(factory interface{}) {
				switch lifecycle {
				case Factory:
					container.BindFactory("service", factory)
				case Singleton:
					container.Bind("service", factory)
				case Scoped:
					container.BindScoped("service", factory)
				}
			}
			original := new(fwcontext.Request)
			bind(func(*http.Request, ...fwcontext.RequestOption) (*fwcontext.Request, error) {
				close(started)
				<-release
				return original, nil
			})
			finished := make(chan containerResolutionResult, 1)
			go func() {
				value, err := scope.Make("service", nil)
				finished <- containerResolutionResult{value, err}
			}()
			<-started
			replacement := new(fwcontext.Request)
			bind(func(*http.Request, ...fwcontext.RequestOption) (*fwcontext.Request, error) { return replacement, nil })
			close(release)
			old := <-finished
			if lifecycle == Scoped {
				if old.value != nil || old.err == nil || !strings.Contains(old.err.Error(), "binding changed") {
					t.Fatalf("已失效的作用域工厂应返回空实例和错误：%+v", old)
				}
			} else if old.err != nil || old.value != original {
				t.Fatalf("原调用未收到成功结果：%+v", old)
			}
			if value, err := scope.Make("service", nil); err != nil || value != replacement {
				t.Fatalf("新代际工厂未生效: value=%v err=%v", value, err)
			}
		})
	}
}

// TestContainerLazyScopeWaitGraph 防止懒初始化遗漏并发 Scoped 构建的循环等待索引。
func TestContainerLazyScopeWaitGraph(t *testing.T) {
	container := NewContainer()
	firstStarted := make(chan struct{})
	secondStarted := make(chan struct{})
	container.BindScoped("first", func(current *Container) (interface{}, error) {
		close(firstStarted)
		<-secondStarted
		return current.Make("second")
	})
	container.BindScoped("second", func(current *Container) (interface{}, error) {
		close(secondStarted)
		<-firstStarted
		return current.Make("first")
	})
	scope := container.NewScope()
	results := make(chan error, 2)
	for _, service := range []string{"first", "second"} {
		go func() {
			_, err := scope.Make(service)
			results <- err
		}()
	}
	const resolutionDeadline = 5 * time.Second
	timer := time.NewTimer(resolutionDeadline)
	defer timer.Stop()
	for range 2 {
		select {
		case err := <-results:
			if err == nil || !strings.Contains(err.Error(), "circular") {
				t.Fatalf("Scoped 循环应返回明确错误: %v", err)
			}
		case <-timer.C:
			t.Fatal("Scoped 循环构建发生死锁")
		}
	}
	if err := scope.Close(); err != nil {
		t.Fatalf("构建失败后的空作用域关闭失败: %v", err)
	}
}

// TestAutomaticModelFactoryAllocationMatchesRegisteredFactory 防止自动模型热路径重复分析已经装配的工厂签名。
func TestAutomaticModelFactoryAllocationMatchesRegisteredFactory(t *testing.T) {
	app := newAutomaticModelApp(t, "allocation")
	if err := app.BindFactory("manual.model", automaticModelFactory(reflect.TypeFor[automaticUserModel]())); err != nil {
		t.Fatalf("注册等价模型工厂失败: %v", err)
	}
	measure := func(key string) float64 {
		return testing.AllocsPerRun(100, func() {
			value, err := app.Make(key)
			if err != nil || value.(*automaticUserModel).Model == nil {
				panic("模型工厂必须构造完整的独立模型")
			}
		})
	}
	manual := measure("manual.model")
	typedKey, err := modelTypeServiceKey(reflect.TypeFor[*automaticUserModel]())
	if err != nil {
		t.Fatalf("获取模型类型键失败: %v", err)
	}
	for _, key := range []string{"model.User", typedKey} {
		automatic := measure(key)
		if automatic > manual {
			t.Fatalf("自动模型工厂 %s 比相同的显式工厂增加热路径分配: automatic=%g manual=%g", key, automatic, manual)
		}
	}
}

// BenchmarkContainerRequestFactoryDispatch 隔离容器调度，避免请求构造器的其它优化混入当前分配证据。
func BenchmarkContainerRequestFactoryDispatch(b *testing.B) {
	container := NewContainer()
	request := new(fwcontext.Request)
	container.BindFactory("request", func(*http.Request, ...fwcontext.RequestOption) (*fwcontext.Request, error) { return request, nil })
	parameters := []interface{}{new(http.Request), fwcontext.RequestOption(func(*fwcontext.Request) error { return nil })}
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		if _, err := container.MakeContext(ctx, "request", parameters...); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkContainerEmptyScope 记录没有 Scoped 资源的请求作用域创建和同步关闭成本。
func BenchmarkContainerEmptyScope(b *testing.B) {
	container := NewContainer()
	b.ReportAllocs()
	for b.Loop() {
		scope := container.NewScope()
		if closed, err := scope.CloseIfIdle(); !closed || err != nil {
			b.Fatalf("空作用域关闭失败: closed=%v err=%v", closed, err)
		}
	}
}

// 等待中的构建可同时派生多个依赖。重复登记同一条边不得撤销其它等待者的登记。
func TestContainerOverlappingWaitEdgeAllocations(t *testing.T) {
	for name, lifecycle := range map[string]LifecycleType{"单例": Singleton, "作用域": Scoped} {
		t.Run(name, func(t *testing.T) {
			var graph buildWaitGraph
			parent := emptyResolution.push("parent", "parent@1", lifecycle)
			child := parent.push("child", "child@2", lifecycle)
			const other, target = "other@3", "target@4"
			if _, err := graph.addEdgesLocked(parent, target, "target", lifecycle); err != nil {
				t.Fatal(err)
			}
			if _, err := graph.addEdgesLocked(child, other, "other", lifecycle); err != nil {
				t.Fatal(err)
			}
			// 父节点已等待同一目标，子节点另有未结束的等待，可复用两者的邻接表。
			allocations := testing.AllocsPerRun(100, func() {
				added, err := graph.addEdgesLocked(child, target, "target", lifecycle)
				if err != nil || len(added) != 1 || added[0] != "child@2" {
					t.Fatalf("本次只应负责子节点新建的等待边：%v，错误 %v", added, err)
				}
				graph.removeEdgesLocked(added, target)
			})
			const allocationBudget = 1
			if allocations > allocationBudget {
				t.Errorf("等待边登记超出分配预算：%.1f > %d", allocations, allocationBudget)
			}
			// 两层都已等待 other，再次登记不应持有任何可撤销的边或额外分配。
			repeated := testing.AllocsPerRun(100, func() {
				added, err := graph.addEdgesLocked(child, other, "other", lifecycle)
				if err != nil || len(added) != 0 {
					t.Fatalf("重复登记不得取得旧边：%v，错误 %v", added, err)
				}
				graph.removeEdgesLocked(added, other)
			})
			if repeated != 0 {
				t.Errorf("重复等待不应分配，实际 %.1f 次", repeated)
			}
			otherChain := emptyResolution.push("other", other, lifecycle)
			if _, err := graph.addEdgesLocked(otherChain, "parent@1", "parent", lifecycle); err == nil {
				t.Fatal("重复等待返回后必须保留旧边并能检出反向等待环")
			}
		})
	}
}

// TestContainerContextFactoryAllocationBudget 防止首层解析状态与唯一栈帧重新拆为两次分配。
func TestContainerContextFactoryAllocationBudget(t *testing.T) {
	container := NewContainer()
	request := new(fwcontext.Request)
	container.BindFactory("request", func(*http.Request, ...fwcontext.RequestOption) (*fwcontext.Request, error) {
		return request, nil
	})
	parameters := []interface{}{new(http.Request), fwcontext.RequestOption(func(*fwcontext.Request) error { return nil })}
	ctx := context.Background()
	allocations := testing.AllocsPerRun(100, func() {
		value, err := container.MakeContext(ctx, "request", parameters...)
		if err != nil || value != request {
			panic("上下文工厂必须返回绑定结果")
		}
	})
	const contextFactoryAllocationBudget = 2
	if allocations > contextFactoryAllocationBudget {
		t.Fatalf("上下文工厂分配超过预算: got=%g maximum=%d", allocations, contextFactoryAllocationBudget)
	}
}

// TestContainerRetainedResolutionBranchesAreIsolated 验证保留的工厂容器可并发派生解析链，互不覆盖上下文或栈帧。
func TestContainerRetainedResolutionBranchesAreIsolated(t *testing.T) {
	type contextKey struct{}
	container := NewContainer()
	container.BindFactory("parent", func(current *Container) interface{} { return current })
	container.BindFactory("child", func(current *Container) interface{} { return current })
	container.BindFactory("leaf", func(current *Container) interface{} { return current.Context().Value(contextKey{}) })
	scope := container.NewScope()
	t.Cleanup(func() {
		if err := scope.Close(); err != nil {
			t.Errorf("关闭测试作用域失败: %v", err)
		}
	})
	parentContext := context.WithValue(context.Background(), contextKey{}, "parent")
	value, err := scope.MakeContext(parentContext, "parent")
	if err != nil {
		t.Fatalf("创建保留容器失败: %v", err)
	}
	parent := value.(*Container)
	const concurrentBranches = 8
	results := make(chan error, concurrentBranches)
	for branch := range concurrentBranches {
		go func() {
			childContext := context.WithValue(parentContext, contextKey{}, branch)
			childValue, childErr := parent.MakeContext(childContext, "child")
			if childErr != nil {
				results <- childErr
				return
			}
			child := childValue.(*Container)
			leaf, leafErr := child.Make("leaf")
			if leafErr != nil || leaf != branch || child.Context() != childContext {
				results <- fmt.Errorf("分支上下文被覆盖: branch=%d leaf=%v err=%v", branch, leaf, leafErr)
				return
			}
			if _, cycleErr := child.Make("parent"); cycleErr == nil || !strings.Contains(cycleErr.Error(), "parent -> child -> parent") {
				results <- fmt.Errorf("分支循环依赖链丢失: %v", cycleErr)
				return
			}
			results <- nil
		}()
	}
	for range concurrentBranches {
		if branchErr := <-results; branchErr != nil {
			t.Error(branchErr)
		}
	}
	leaf, err := parent.Make("leaf")
	if err != nil || leaf != "parent" || parent.Context() != parentContext {
		t.Fatalf("子解析污染父容器: leaf=%v err=%v", leaf, err)
	}
}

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

func TestContainerBuildExitSignalsWaitersAndAllowsRetry(t *testing.T) {
	for _, lifecycle := range []struct {
		name   string
		scoped bool
	}{{name: "单例"}, {name: "作用域", scoped: true}} {
		t.Run(lifecycle.name, func(t *testing.T) {
			const service = "abandoned-build"
			container := NewContainer()
			makeService := container.Make
			entered, release, exited := make(chan struct{}), make(chan struct{}), make(chan struct{})
			calls := 0
			factory := func() any {
				calls++
				if calls == 1 {
					close(entered)
					<-release
					runtime.Goexit()
				}
				return "ready"
			}
			var scope *ContainerScope
			if lifecycle.scoped {
				container.BindScoped(service, factory)
				scope = container.NewScope()
				makeService = scope.Make
			} else {
				container.Bind(service, factory)
			}
			go func() {
				defer close(exited)
				_, _ = makeService(service)
			}()
			<-entered
			var active *buildState
			if scope == nil {
				state := container.sharedState()
				state.lock.RLock()
				active = state.building[service]
				state.lock.RUnlock()
			} else {
				scope.state.lock.Lock()
				for _, building := range scope.state.building {
					active = building
				}
				scope.state.lock.Unlock()
			}
			close(release)
			<-exited
			if active == nil {
				t.Fatal("已进入工厂的调用应登记在途状态")
			}
			select {
			case <-active.done:
				if !errors.Is(active.err, ErrContainerBuildAborted) || active.instance != nil {
					t.Fatalf("未返回的工厂不能发布实例: %#v，%v", active.instance, active.err)
				}
			default:
				t.Fatal("工厂退出时没有释放其余等待者")
			}
			if instance, err := makeService(service); err != nil || instance != "ready" || calls != 2 {
				t.Fatalf("后续调用不能重试: %#v，%v，调用 %d 次", instance, err, calls)
			}
			if scope != nil {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				if err := scope.CloseContext(ctx); err != nil {
					t.Fatalf("作用域应在清理后关闭: %v", err)
				}
			}
		})
	}
}
