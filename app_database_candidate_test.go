package framework

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"github.com/zhuhanxin0308/thinkgo/v3/env"
)

type configuringDatabaseConnection struct {
	initializationOwnedConnection
	configure func()
}

func (connection *configuringDatabaseConnection) SetLocation(*time.Location) {
	if connection.configure != nil {
		connection.configure()
	}
}

func newConfiguringDatabaseConnection(name string) *configuringDatabaseConnection {
	return &configuringDatabaseConnection{initializationOwnedConnection: initializationOwnedConnection{
		appFakeManagerConnection: appFakeManagerConnection{identity: db.NewConnectionID(name)},
	}}
}

// 配置失败发生在 Connect 成功之后；惰性工厂必须释放自己的候选并保留已托管别名。
func TestLazyDatabaseConfigurationExitReclaimsCandidate(t *testing.T) {
	for _, mode := range []string{"panic", "Goexit", "已托管别名"} {
		t.Run(mode, func(t *testing.T) {
			app := &App{dbManager: db.NewManager("primary"), env: env.NewEnv()}
			first := newConfiguringDatabaseConnection("first")
			next := newConfiguringDatabaseConnection("next")
			first.configure = func() {
				if mode == "Goexit" {
					runtime.Goexit()
				}
				panic("时区配置失败")
			}
			if mode == "已托管别名" {
				if err := app.dbManager.Add("existing", db.NewDB(first)); err != nil {
					t.Fatal(err)
				}
			}
			attempts := 0
			driver := registerInitializationExitConnector(t, func(db.Config) (db.Connection, error) {
				attempts++
				if attempts == 1 {
					return first, nil
				}
				return next, nil
			})
			spec := databaseConnectionSpec{name: "primary", config: db.Config{Type: driver}}
			if err := app.registerDatabaseConnectionFactory(spec, "primary"); err != nil {
				t.Fatal(err)
			}
			if mode == "Goexit" {
				awaitProviderExit(t, func() error { _, err := app.dbManager.Default(); return err })
			} else if database, err := app.dbManager.Default(); database != nil || err == nil || !strings.Contains(err.Error(), "时区配置失败") {
				t.Fatalf("应保留时区回调错误，得到 %v，%v", database, err)
			}
			wantClosed := int32(1)
			if mode == "已托管别名" {
				wantClosed = 0
			}
			if got := first.closed.Load(); got != wantClosed {
				t.Errorf("失败候选关闭 %d 次，期望 %d", got, wantClosed)
			}
			if database, err := app.dbManager.Default(); database == nil || err != nil || next.closed.Load() != 0 {
				t.Fatalf("后续成功候选应正常发布，错误 %v", err)
			}
			if err := app.dbManager.Close(); err != nil || first.closed.Load() != 1 || next.closed.Load() != 1 {
				t.Errorf("最终关闭次数 %d / %d，错误 %v", first.closed.Load(), next.closed.Load(), err)
			}
		})
	}
}

// 批次中部装配失败时，后续已拨号成功的别名合并为一次关闭，先前发布的连接留给应用。
func TestEagerDatabaseConfigurationExitReclaimsUnpublishedBatch(t *testing.T) {
	for _, policy := range []DatabaseStartupPolicy{DatabaseStartupRequired, DatabaseStartupDegraded} {
		t.Run(string(policy), func(t *testing.T) {
			app := &App{dbManager: db.NewManager("a"), env: env.NewEnv(), databaseStartupPolicy: policy}
			published := newConfiguringDatabaseConnection("published")
			failed := newConfiguringDatabaseConnection("failed")
			unpublished := newConfiguringDatabaseConnection("unpublished")
			failed.configure = func() { panic("批次装配错误") }
			connections := map[string]*configuringDatabaseConnection{
				"a": published, "b": failed, "c": published, "d": unpublished, "e": unpublished,
			}
			driver := registerInitializationExitConnector(t, func(config db.Config) (db.Connection, error) {
				return connections[config.Database], nil
			})
			config := make(map[string]any)
			for name := range connections {
				config[name] = map[string]any{"type": driver, "database": name}
			}
			func() {
				defer func() {
					if reason := recover(); reason != "批次装配错误" {
						t.Errorf("配置异常被覆盖：%v", reason)
					}
				}()
				app.initDatabaseConnections(map[string]any{"connections": config}, "a")
			}()
			if published.closed.Load() != 0 || failed.closed.Load() != 1 || unpublished.closed.Load() != 1 {
				t.Errorf("失败后关闭次数：已发布 %d，失败 %d，尚未发布的共享连接 %d", published.closed.Load(), failed.closed.Load(), unpublished.closed.Load())
			}
			if err := app.dbManager.Close(); err != nil || published.closed.Load() != 1 {
				t.Errorf("关停未正确释放已发布连接：%v，次数 %d", err, published.closed.Load())
			}
		})
	}
}
