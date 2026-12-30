package framework_test

import (
	"strings"
	"testing"
	"testing/synctest"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
)

func TestIndependentFactoryBridgeWaitDiagnosticOrder(t *testing.T) {
	for _, lifetime := range []string{"singleton", "scoped"} {
		t.Run(lifetime, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				container := framework.NewContainer()
				bind, makeService := container.Bind, container.Make
				if lifetime == "scoped" {
					scope := container.NewScope()
					defer scope.Close()
					bind, makeService = container.BindScoped, scope.Make
				}
				xReady, yReady := make(chan struct{}), make(chan struct{})
				allowX, allowY := make(chan struct{}), make(chan struct{})
				container.BindFactory("bridgeY", func(c *framework.Container) (any, error) { return c.Make("Y") })
				container.BindFactory("bridgeX", func(c *framework.Container) (any, error) { return c.Make("X") })
				bind("X", func(c *framework.Container) (any, error) {
					close(xReady)
					<-allowX
					return c.Make("bridgeY")
				})
				bind("Y", func(c *framework.Container) (any, error) {
					close(yReady)
					<-allowY
					return c.Make("bridgeX")
				})
				results := make(chan error, 2)
				go func() { _, err := makeService("X"); results <- err }()
				go func() { _, err := makeService("Y"); results <- err }()
				<-xReady
				<-yReady
				// 先让 Y 经其工厂等待 X，随后 X 经另一工厂命中环，固定诊断的起点与路径。
				close(allowY)
				synctest.Wait()
				close(allowX)
				for range 2 {
					err := <-results
					want := "circular " + lifetime + " dependency detected: X -> bridgeY -> Y"
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Fatalf("跨协程等待链诊断顺序错误: want=%s got=%v", want, err)
					}
				}
			})
		})
	}
}
