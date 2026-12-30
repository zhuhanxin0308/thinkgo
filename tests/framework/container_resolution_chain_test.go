package framework_test

import (
	"context"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
)

func newFactoryResolutionChain(depth int) *framework.Container {
	container := framework.NewContainer()
	for index := range depth {
		next := "step." + strconv.Itoa(index+1)
		container.BindFactory("step."+strconv.Itoa(index), func(injected *framework.Container) (interface{}, error) {
			if index+1 == depth {
				return struct{}{}, nil
			}
			return injected.Make(next)
		})
	}
	return container
}

// 长依赖链不能随深度反复复制全部祖先；预算保留架构、编译器和运行时的余量。
func TestFactoryResolutionChainHasLinearAllocationBudget(t *testing.T) {
	const (
		depth              = 64
		iterations         = 16
		measurementSamples = 3
		bytesPerStep       = 512
		measurementSlack   = 64 << 10
	)
	container := newFactoryResolutionChain(depth)
	if _, err := container.Make("step.0"); err != nil {
		t.Fatal(err)
	}
	var smallest uint64 = ^uint64(0)
	for range measurementSamples {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for range iterations {
			if _, err := container.Make("step.0"); err != nil {
				t.Fatal(err)
			}
		}
		runtime.ReadMemStats(&after)
		if allocated := after.TotalAlloc - before.TotalAlloc; allocated < smallest {
			smallest = allocated
		}
	}
	if budget := uint64(depth*iterations*bytesPerStep + measurementSlack); smallest > budget {
		t.Fatalf("%d 层依赖解析重复复制了祖先状态：%d 字节，线性预算 %d", depth, smallest, budget)
	}
}

// 外层构建已退役而内层仍在运行时，沿用内层上下文与循环保护，同时允许回指已发布外层。
func TestResolutionChainRetiresOnlyCompletedAncestors(t *testing.T) {
	type contextKey struct{}
	container := framework.NewContainer()
	entered, proceed := make(chan struct{}), make(chan struct{})
	finished := make(chan error, 1)
	var retained *framework.Container
	container.BindFactory("bridge", func(injected *framework.Container) (interface{}, error) {
		if injected.Context().Value(contextKey{}) != "active" {
			return nil, fmt.Errorf("尚未完成的内层构建丢失上下文")
		}
		if _, err := injected.Make("inner"); err == nil || !strings.Contains(err.Error(), "inner -> bridge -> inner") {
			return nil, fmt.Errorf("内层循环保护或诊断顺序有误：%v", err)
		}
		return injected.Make("outer")
	})
	container.Bind("inner", func(injected *framework.Container) (interface{}, error) {
		retained = injected
		close(entered)
		<-proceed
		return injected.Make("bridge")
	})
	container.Bind("outer", func(injected *framework.Container) (interface{}, error) {
		go func() {
			value, err := injected.Make("inner")
			if err == nil && value != "ready" {
				err = fmt.Errorf("已发布的外层实例不一致：%v", value)
			}
			finished <- err
		}()
		<-entered
		return "ready", nil
	})
	value, err := container.MakeContext(context.WithValue(t.Context(), contextKey{}, "active"), "outer")
	close(proceed)
	if err != nil || value != "ready" {
		t.Fatalf("外层构建失败：%v，%v", value, err)
	}
	const completionTimeout = 2 * time.Second
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(completionTimeout):
		t.Fatal("退役祖先造成并发子解析死锁")
	}
	if retained.Context() != context.Background() {
		t.Fatal("内层完成后仍保留构建期上下文")
	}
}

func BenchmarkFactoryResolutionChain(b *testing.B) {
	for _, depth := range []int{1, 8, 32, 128} {
		b.Run(strconv.Itoa(depth), func(b *testing.B) {
			container := newFactoryResolutionChain(depth)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := container.Make("step.0"); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
