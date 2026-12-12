//go:build cgo

package db

import (
	"errors"
	"runtime"
	"testing"
	"testing/synctest"
)

// 两条交接链可观察同一来源，中间包装器的另一笔独立租约必须继续阻止物理关闭。
func TestSQLiteOverlappingInheritedObserversFinishIndependently(t *testing.T) {
	for _, mode := range []string{"error", "panic", "Goexit"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, native := newSQLiteQuoteDatabase(t)
				physical := &leaseHistorySQLite{SQLConnection: native}
				source, middle, other, primary := NewDB(physical), NewDB(physical), NewDB(physical), NewDB(physical)
				manager := NewManager("primary")
				if err := manager.Add("primary", primary); err != nil {
					t.Fatal(err)
				}
				exited := errors.New("业务回调退出")
				exit, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
				go func() {
					defer close(done)
					defer func() {
						if value := recover(); mode == "panic" && value != exited || mode != "panic" && value != nil {
							t.Errorf("回调的 panic 结果错误: %v", value)
						}
					}()
					err := source.WithConnection(func(Connection) error {
						<-exit
						switch mode {
						case "panic":
							panic(exited)
						case "Goexit":
							runtime.Goexit()
						}
						return exited
					})
					if mode != "error" || !errors.Is(err, exited) {
						t.Errorf("回调返回错误不符合预期: %v", err)
					}
				}()
				go func() {
					err := middle.WithConnection(func(connection Connection) error {
						<-release
						_, err := connection.(ContextualRawQueryable).QueryContext(t.Context(), "SELECT 1")
						return err
					})
					if err != nil {
						t.Errorf("中间包装器的实际数据库查询失败: %v", err)
					}
				}()
				synctest.Wait()
				owner := primary.connection
				if !middle.connection.inheritLeases(source.connection, true) || !other.connection.inheritLeases(source.connection, true) ||
					!owner.inheritLeases(middle.connection, true) || !owner.inheritLeases(other.connection, true) {
					t.Fatal("活跃来源的重叠交接被拒绝")
				}
				if got := pendingInheritedLeaseCount(owner); got != 2 {
					t.Errorf("两条路径指向同一借用时应只订阅一次，实际持有 %d 组", got)
				}
				result := make(chan error, 1)
				go func() { result <- manager.Close() }()
				synctest.Wait()
				close(exit)
				<-done
				synctest.Wait()
				if physical.closes.Load() != 0 {
					t.Error("中间包装器仍在使用，物理驱动已提前关闭")
				}
				for _, handle := range []*managedConnection{middle.connection, other.connection, owner} {
					n := pendingInheritedLeaseCount(handle)
					if handle != owner && n != 0 || handle == owner && n != 1 {
						t.Errorf("来源退出后未解除已结束的观察关系: 剩余 %d", n)
					}
				}
				close(release)
				if err := <-result; err != nil || physical.closes.Load() != 1 {
					t.Errorf("所有回调退出后应完成一次物理关闭: %d %v", physical.closes.Load(), err)
				}
			})
		})
	}
}
