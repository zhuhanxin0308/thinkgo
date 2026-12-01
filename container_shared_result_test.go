package framework

import (
	"errors"
	"testing"
	"testing/synctest"
)

// 同一次构建的发起者与等待者应收到相同结果，失效的作用域资源仍由作用域回收。
func TestSharedBuildFailureResult(t *testing.T) {
	for _, lifecycle := range []string{"singleton", "scoped"} {
		for _, invalidate := range []bool{false, true} {
			name := lifecycle + "/工厂失败"
			if invalidate {
				name = lifecycle + "/绑定失效"
			}
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					const key = "billing"
					container := NewContainer()
					scope := container.NewScope()
					bind := container.Bind
					if lifecycle == "scoped" {
						bind = container.BindScoped
					}
					resource := &reboundScopedResource{}
					failure := errors.New("配置不可用")
					entered, release := make(chan struct{}), make(chan struct{})
					bind(key, func() (*reboundScopedResource, error) {
						close(entered)
						<-release
						if invalidate {
							return resource, nil
						}
						return resource, failure
					})
					type result struct {
						instance any
						err      error
					}
					results := make(chan result, 2)
					resolve := func() {
						instance, err := scope.Make(key)
						results <- result{instance, err}
					}
					go resolve()
					<-entered
					go resolve()
					synctest.Wait()
					if invalidate {
						container.Delete(key)
					}
					close(release)
					first, second := <-results, <-results
					if first.instance != nil || second.instance != nil || first.err == nil || first.err != second.err {
						t.Errorf("失败构建结果不一致: %+v, %+v", first, second)
					}
					if !invalidate && !errors.Is(first.err, failure) {
						t.Errorf("工厂失败原因丢失: %v", first.err)
					}
					container.Instance(key, "新服务")
					if got, err := scope.Make(key); got != "新服务" || err != nil {
						t.Errorf("后续解析失败: %v, %v", got, err)
					}
					if err := scope.Close(); err != nil {
						t.Fatal(err)
					}
					var wantCloses int32
					if invalidate && lifecycle == "scoped" {
						wantCloses = 1
					}
					if got := resource.closed.Load(); got != wantCloses {
						t.Errorf("关闭次数为 %d，期望 %d", got, wantCloses)
					}
				})
			})
		}
	}
}
