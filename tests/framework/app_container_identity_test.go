package framework_test

import (
	"sync"
	"testing"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
)

func TestAppContainerReadWhileRefreshingItsOwnedBinding(t *testing.T) {
	app := framework.NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })
	container := app.Container()
	if container == nil {
		t.Fatal("missing constructed container")
	}
	var workers sync.WaitGroup
	start := make(chan struct{})
	workers.Go(func() {
		<-start
		for range 100 {
			if err := app.Instance(string(framework.ServiceContainer), container); err != nil {
				t.Error(err)
				return
			}
		}
	})
	workers.Go(func() {
		<-start
		for range 100 {
			if app.Container() != container {
				t.Error("app replaced its identity")
				return
			}
			if got, err := app.ResolveService(framework.ServiceContainer); err != nil || got != container {
				t.Errorf("container identity changed in resolver: %v %v", got, err)
				return
			}
		}
	})
	close(start)
	workers.Wait()
}
