package framework_test

import (
	"context"
	"runtime"
	"strconv"
	"testing"
	"weak"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
)

type chainContextMarker struct{ tag [64]byte }
type chainContextKey struct{}

// 连续显式重绑独立上下文，保留最后的工厂视图。祖先服务名仍用于循环检查，但祖先上下文应可回收。
func TestIndependentReboundFactoryChainReleasesAncestorContexts(t *testing.T) {
	const depth = 16
	container := framework.NewContainer()
	for step := range depth {
		container.BindFactory("step."+strconv.Itoa(step), func(injected *framework.Container) interface{} { return injected })
	}
	view, markers := func() (*framework.Container, []weak.Pointer[chainContextMarker]) {
		current := container
		var refs []weak.Pointer[chainContextMarker]
		for step := range depth {
			marker := &chainContextMarker{}
			marker.tag[0] = byte(step)
			refs = append(refs, weak.Make(marker))
			ctx := context.WithValue(context.Background(), chainContextKey{}, marker)
			value, err := current.MakeContext(ctx, "step."+strconv.Itoa(step))
			if err != nil {
				t.Fatal(err)
			}
			current = value.(*framework.Container)
		}
		return current, refs
	}()
	runtime.GC()
	runtime.GC()
	for step, ref := range markers[:depth-1] {
		if ref.Value() != nil {
			t.Errorf("显式重绑后的视图仍保留第 %d 层旧上下文", step)
		}
	}
	if current := markers[depth-1].Value(); current == nil || view.Context().Value(chainContextKey{}) != current {
		t.Fatal("当前工厂视图丢失上下文")
	}
	if _, err := view.Make("step.0"); err == nil {
		t.Fatal("释放祖先上下文后丢失对应的服务循环检查")
	}
	runtime.KeepAlive(view)
}
