package framework

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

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
