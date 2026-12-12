package framework

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"github.com/zhuhanxin0308/thinkgo/v3/env"
)

// parallelDatabaseConnector 在所有连接器进入后才放行，用于证明初始化不会被首个连接串行阻塞。
type parallelDatabaseConnector struct {
	entered *atomic.Int32
	release <-chan struct{}
}

func (c *parallelDatabaseConnector) Connect(db.Config) (db.Connection, error) {
	c.entered.Add(1)
	<-c.release
	return &appFakeManagerConnection{identity: db.NewConnectionID("parallel-test")}, nil
}

var parallelDatabaseConnectorSequence atomic.Uint64

// TestInitDatabaseConnectionsUsesBoundedParallelism 验证多个连接可同时初始化，且均被安装。
func TestInitDatabaseConnectionsUsesBoundedParallelism(t *testing.T) {
	assertDatabaseInitializationConcurrency(t, 4, 4)
}

// TestInitDatabaseConnectionsCapsWorkerCount 验证配置项超过上限时不会额外启动连接。
func TestInitDatabaseConnectionsCapsWorkerCount(t *testing.T) {
	assertDatabaseInitializationConcurrency(t, maxDatabaseInitializationConcurrency*2, maxDatabaseInitializationConcurrency)
}

func assertDatabaseInitializationConcurrency(t *testing.T, connectionCount, wantBlocked int) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		connectorName := fmt.Sprintf("parallel_init_%d", parallelDatabaseConnectorSequence.Add(1))
		release := make(chan struct{})
		var entered atomic.Int32
		if err := db.RegisterConnector(connectorName, &parallelDatabaseConnector{entered: &entered, release: release}); err != nil {
			t.Fatal(err)
		}
		connections := make(map[string]interface{}, connectionCount)
		for i := range connectionCount {
			name := fmt.Sprintf("connection_%d", i)
			connections[name] = map[string]interface{}{"type": connectorName, "database": name}
		}
		app := &App{dbManager: db.NewManager("connection_0"), env: env.NewEnv()}
		done := make(chan struct{})
		go func() {
			app.initDatabaseConnections(map[string]interface{}{"connections": connections}, "connection_0")
			close(done)
		}()

		// 连接器都阻塞于 release；Wait 返回前所有可运行的 worker 都有机会进入。
		synctest.Wait()
		blocked := int(entered.Load())
		close(release)
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("放行后数据库连接初始化未完成")
		}
		if blocked != wantBlocked {
			t.Fatalf("放行前进入 %d 个连接器，期望 %d（共 %d 个配置）", blocked, wantBlocked, connectionCount)
		}
		if got := int(entered.Load()); got != connectionCount {
			t.Fatalf("放行后执行了 %d 次连接，期望 %d", got, connectionCount)
		}
		for name := range connections {
			if conn, err := app.dbManager.Connection(name); err != nil || conn == nil {
				t.Fatalf("连接 %q 未安装到数据库管理器: connection=%v err=%v", name, conn, err)
			}
		}
		if app.db == nil {
			t.Fatal("默认数据库连接应绑定到 ServiceDB")
		}
	})
}

type panicDatabaseConnector struct{}

func (*panicDatabaseConnector) Connect(db.Config) (db.Connection, error) {
	panic("connector panic marker")
}

// TestConnectDatabaseSafelyConvertsConnectorPanic 验证第三方连接器异常不会越过 worker 崩溃宿主进程。
func TestConnectDatabaseSafelyConvertsConnectorPanic(t *testing.T) {
	connectorName := fmt.Sprintf("panic_init_%d", time.Now().UnixNano())
	if err := db.RegisterConnector(connectorName, &panicDatabaseConnector{}); err != nil {
		t.Fatalf("注册 panic 测试连接器失败: %v", err)
	}
	app := &App{dbManager: db.NewManager("primary"), env: env.NewEnv()}
	app.initDatabaseConnections(map[string]interface{}{
		"connections": map[string]interface{}{
			"primary": map[string]interface{}{"type": connectorName, "database": "test"},
		},
	}, "primary")
	if app.db != nil {
		t.Fatal("连接器 panic 后不应安装数据库连接")
	}
	if app.StartupError() != nil {
		t.Fatalf("连接器 panic 属于可恢复连接失败，不应升级为启动错误: %v", app.StartupError())
	}
	if _, err := connectDatabaseSafely(db.Config{Type: connectorName}); err == nil || !strings.Contains(err.Error(), "connector panic marker") {
		t.Fatalf("连接器 panic 应转换为可观察错误，实际为 %v", err)
	}
}
