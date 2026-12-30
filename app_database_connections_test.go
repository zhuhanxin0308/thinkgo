package framework

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"github.com/zhuhanxin0308/thinkgo/v3/env"
	"github.com/zhuhanxin0308/thinkgo/v3/health"
)

type appFakeManagerConnector struct{}

type appFakeManagerConnection struct {
	identity db.ConnectionID
}

func (c *appFakeManagerConnector) Connect(config db.Config) (db.Connection, error) {
	return &appFakeManagerConnection{identity: db.NewConnectionID("app-manager-test")}, nil
}

func (c *appFakeManagerConnection) ConnectionID() db.ConnectionID {
	return c.identity
}

func (c *appFakeManagerConnection) Select(context.Context, db.SelectRequest) ([]map[string]interface{}, error) {
	return nil, nil
}

func (c *appFakeManagerConnection) Insert(context.Context, db.InsertRequest) (db.InsertResult, error) {
	return db.InsertResult{}, nil
}

func (c *appFakeManagerConnection) Update(context.Context, db.UpdateRequest) (db.UpdateResult, error) {
	return db.UpdateResult{}, nil
}

func (c *appFakeManagerConnection) Delete(context.Context, db.DeleteRequest) (db.DeleteResult, error) {
	return db.DeleteResult{}, nil
}

func (c *appFakeManagerConnection) Count(context.Context, db.CountRequest) (int64, error) {
	return 0, nil
}

func (c *appFakeManagerConnection) Close() error {
	return nil
}

func TestAppInitializesMultiDatabaseManager(t *testing.T) {
	connectorName := fmt.Sprintf("test-manager-%d", time.Now().UnixNano())
	if err := db.RegisterConnector(connectorName, &appFakeManagerConnector{}); err != nil {
		t.Fatalf("注册多数据库测试连接器失败: %v", err)
	}

	baseDir := t.TempDir()
	writeTestAppConfigFiles(t, baseDir)
	setDatabaseStartupPolicyForTest(t, baseDir, DatabaseStartupRequired)
	configDir := filepath.Join(baseDir, "config")

	databaseConfig := map[string]interface{}{
		"default": "primary",
		"connections": map[string]interface{}{
			"primary": map[string]interface{}{
				"type":     connectorName,
				"database": "primary-db",
			},
			"analytics": map[string]interface{}{
				"type":     connectorName,
				"database": "analytics-db",
			},
		},
	}
	content, err := json.Marshal(databaseConfig)
	if err != nil {
		t.Fatalf("序列化数据库配置失败，错误为 %v", err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "database.json"), content, 0o644); err != nil {
		t.Fatalf("写入数据库配置失败，错误为 %v", err)
	}

	app := mustBuildTestApp(t, baseDir)
	t.Cleanup(func() { _ = app.Close() })
	if app.db == nil {
		t.Fatal("默认数据库连接应初始化成功")
	}
	if app.dbManager == nil {
		t.Fatal("多数据库管理器应初始化成功")
	}
	connection, err := app.dbManager.Connection("analytics")
	if err != nil {
		t.Fatalf("analytics 连接应可读取，错误为 %v", err)
	}
	if connection == nil {
		t.Fatal("analytics 连接实例不应为空")
	}
}

type lazyAppDatabaseConnector struct {
	calls *atomic.Int32
}

func (connector *lazyAppDatabaseConnector) Connect(configuration db.Config) (db.Connection, error) {
	connector.calls.Add(1)
	return &appFakeManagerConnection{identity: db.NewConnectionID("lazy-" + configuration.Database)}, nil
}

// TestDefaultDatabasePolicyMatchesThinkPHPLazyConnection 验证默认项目只在启动时
// 校验数据库配置，并在业务首次解析默认连接时才真正调用连接器。
func TestDefaultDatabasePolicyMatchesThinkPHPLazyConnection(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	var calls atomic.Int32
	connectorName := fmt.Sprintf("lazy_app_%d", time.Now().UnixNano())
	if err := db.RegisterConnector(connectorName, &lazyAppDatabaseConnector{calls: &calls}); err != nil {
		t.Fatalf("注册惰性测试连接器失败: %v", err)
	}
	databaseConfig := fmt.Sprintf(`{
  "default": "mysql",
  "connections": {
    "mysql": {"type": %q, "database": "thinkphp"}
  }
}`, connectorName)
	if err := os.WriteFile(filepath.Join(basePath, "config", "database.json"), []byte(databaseConfig), 0o600); err != nil {
		t.Fatalf("写入数据库配置失败: %v", err)
	}

	application := NewApp(basePath)
	if err := application.Initialize(); err != nil {
		t.Fatalf("初始化应用失败: %v", err)
	}
	t.Cleanup(func() { _ = application.Close() })
	if application.databaseStartupPolicy != DatabaseStartupLazy {
		t.Fatalf("未显式配置时应使用 lazy 策略，实际为 %q", application.databaseStartupPolicy)
	}
	if calls.Load() != 0 || application.db != nil {
		t.Fatalf("应用启动不得连接数据库: calls=%d db=%#v", calls.Load(), application.db)
	}
	if report := application.health.Readiness(context.Background()); !report.Healthy() {
		t.Fatalf("尚未使用的惰性数据库不应让应用未就绪: %#v", report)
	}

	first, err := ResolveServiceAs[*db.DB](application, ServiceDB)
	if err != nil || first == nil {
		t.Fatalf("首次解析默认数据库失败: database=%#v err=%v", first, err)
	}
	second, err := ResolveServiceAs[*db.DB](application, ServiceDB)
	if err != nil || second != first {
		t.Fatalf("后续解析必须复用默认数据库: first=%#v second=%#v err=%v", first, second, err)
	}
	if application.DB() != first || calls.Load() != 1 {
		t.Fatalf("DB facade 应复用惰性连接: facade=%#v calls=%d", application.DB(), calls.Load())
	}
}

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

var databaseExitTestSequence atomic.Uint64

type initializationExitConnector struct {
	connect func(db.Config) (db.Connection, error)
}

func (connector *initializationExitConnector) Connect(config db.Config) (db.Connection, error) {
	return connector.connect(config)
}

func registerInitializationExitConnector(t *testing.T, connect func(db.Config) (db.Connection, error)) string {
	t.Helper()
	name := fmt.Sprintf("initialization_exit_%d", databaseExitTestSequence.Add(1))
	if err := db.RegisterConnector(name, &initializationExitConnector{connect: connect}); err != nil {
		t.Fatal(err)
	}
	return name
}

// 每个配置都必须发布终结结果；全部连接器退出也不能耗尽仍有待处理任务的 worker。
func TestDatabaseInitializationReportsExitedConnectors(t *testing.T) {
	for _, count := range []int{1, maxDatabaseInitializationConcurrency + 3} {
		t.Run(fmt.Sprintf("connections_%d", count), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				connector := registerInitializationExitConnector(t, func(db.Config) (db.Connection, error) {
					runtime.Goexit()
					return nil, nil
				})
				specs := make([]databaseConnectionSpec, count)
				for index := range specs {
					specs[index] = databaseConnectionSpec{
						name:   fmt.Sprintf("connection_%d", index),
						config: db.Config{Type: connector},
					}
				}
				done := make(chan map[string]databaseConnectionResult, 1)
				go func() { done <- initializeDatabaseConnections(specs) }()
				synctest.Wait()
				select {
				case results := <-done:
					if len(results) != count {
						t.Fatalf("配置有 %d 项，仅发布 %d 项结果", count, len(results))
					}
					for _, spec := range specs {
						result := results[spec.name]
						if result.name != spec.name || result.database != nil || result.err == nil {
							t.Fatalf("退出的连接器未报告对应失败：%+v", result)
						}
					}
				default:
					t.Fatal("连接器退出后，未处理配置仍阻塞初始化")
				}
			})
		})
	}
}

// 默认连接异常退出必须走既有策略分支：required 阻断启动，degraded 保留自动重试工厂。
func TestDatabaseInitializationExitPreservesStartupPolicy(t *testing.T) {
	for _, policy := range []DatabaseStartupPolicy{DatabaseStartupRequired, DatabaseStartupDegraded} {
		t.Run(string(policy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				connector := registerInitializationExitConnector(t, func(db.Config) (db.Connection, error) {
					if calls.Add(1) == 1 {
						runtime.Goexit()
					}
					return &appFakeManagerConnection{identity: db.NewConnectionID("recovered")}, nil
				})
				app := &App{
					dbManager:             db.NewManager("primary"),
					env:                   env.NewEnv(),
					databaseStartupPolicy: policy,
				}
				app.initDatabaseConnections(map[string]interface{}{
					"connections": map[string]interface{}{
						"primary": map[string]interface{}{"type": connector},
					},
				}, "primary")
				if app.db != nil || app.databaseReadinessError() == nil {
					t.Fatal("失败的默认连接被报告为就绪")
				}
				connection, err := app.dbManager.Default()
				if policy == DatabaseStartupRequired {
					if app.StartupError() == nil || !errors.Is(err, db.ErrConnectionNotFound) || calls.Load() != 1 {
						t.Fatalf("required 启动失败语义改变：启动错误=%v，连接错误=%v，次数=%d", app.StartupError(), err, calls.Load())
					}
				} else if app.StartupError() != nil || err != nil || connection == nil || calls.Load() != 2 || app.databaseReadinessError() != nil {
					t.Fatalf("degraded 未恢复默认连接：启动错误=%v，连接错误=%v，次数=%d", app.StartupError(), err, calls.Load())
				}
				if err := app.dbManager.Close(); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

type initializationOwnedConnection struct {
	appFakeManagerConnection
	closed atomic.Int32
}

func (connection *initializationOwnedConnection) Close() error {
	connection.closed.Add(1)
	return nil
}

// 同一批中的异常不能取消成功连接，也不能抹去普通错误或兼容 nil panic 的诊断。
func TestDatabaseInitializationMixedOutcomes(t *testing.T) {
	t.Setenv("GODEBUG", "panicnil=1")
	synctest.Test(t, func(t *testing.T) {
		failure := errors.New("连接暂不可用")
		backend := &initializationOwnedConnection{
			appFakeManagerConnection: appFakeManagerConnection{identity: db.NewConnectionID("mixed")},
		}
		connector := registerInitializationExitConnector(t, func(config db.Config) (db.Connection, error) {
			switch config.Database {
			case "error":
				return nil, failure
			case "panic":
				panic("连接器异常")
			case "nilpanic":
				panic(nil)
			case "exit":
				runtime.Goexit()
			}
			return backend, nil
		})
		names := []string{"success", "error", "panic", "nilpanic", "exit"}
		specs := make([]databaseConnectionSpec, len(names))
		for index, name := range names {
			specs[index] = databaseConnectionSpec{name: name, config: db.Config{Type: connector, Database: name}}
		}
		results := initializeDatabaseConnections(specs)
		if len(results) != len(names) {
			t.Fatalf("混合初始化丢失结果：%d", len(results))
		}
		if result := results["error"]; !errors.Is(result.err, failure) || result.database != nil {
			t.Fatalf("普通连接错误被覆盖：%+v", result)
		}
		for _, name := range []string{"panic", "nilpanic"} {
			result := results[name]
			if result.database != nil || result.err == nil || !strings.Contains(result.err.Error(), "panic:") {
				t.Fatalf("异常诊断丢失：%s，%+v", name, result)
			}
		}
		if result := results["exit"]; result.database != nil || !errors.Is(result.err, db.ErrDatabaseUnavailable) {
			t.Fatalf("异常退出未报告连接不可用：%+v", result)
		}
		success := results["success"]
		if success.err != nil || success.database == nil || backend.closed.Load() != 0 {
			t.Fatalf("成功连接被丢弃或提前关闭：%+v", success)
		}
		if err := success.database.Close(); err != nil {
			t.Fatal(err)
		}
		if backend.closed.Load() != 1 {
			t.Fatalf("成功连接关闭了 %d 次", backend.closed.Load())
		}
	})
}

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

type readinessRuntimeConnection struct {
	appFakeManagerConnection
	unavailable atomic.Bool
	checks      atomic.Int32
}

func (connection *readinessRuntimeConnection) PingContext(ctx context.Context) error {
	connection.checks.Add(1)
	if err := ctx.Err(); err != nil {
		return err
	}
	if connection.unavailable.Load() {
		return errors.New("数据库暂时不可用")
	}
	return nil
}

// TestDatabaseReadinessTracksRuntimeRecovery 验证启动成功后的断连与恢复都由当前探针决定。
func TestDatabaseReadinessTracksRuntimeRecovery(t *testing.T) {
	backend := &readinessRuntimeConnection{appFakeManagerConnection: appFakeManagerConnection{identity: db.NewConnectionID("runtime-readiness")}}
	manager := db.NewManager("primary")
	t.Cleanup(func() { _ = manager.Close() })
	if err := manager.Add("primary", db.NewDB(backend)); err != nil {
		t.Fatal(err)
	}
	app := &App{health: health.NewRegistry(), dbManager: manager, databaseStartupPolicy: DatabaseStartupRequired}
	app.registerDatabaseReadinessCheck()
	for _, unavailable := range []bool{false, true, false} {
		backend.unavailable.Store(unavailable)
		if report := app.health.Readiness(context.Background()); report.Healthy() == unavailable {
			t.Fatalf("readiness 没有反映当前可达性: unavailable=%t report=%#v", unavailable, report)
		}
	}
	if backend.checks.Load() != 3 {
		t.Fatalf("必须每次检查当前连接，实际探测 %d 次", backend.checks.Load())
	}
}

// TestDatabaseReadinessRecoversWithoutBusinessTraffic 验证被流量摘除后仅靠探针也能恢复惰性连接。
func TestDatabaseReadinessRecoversWithoutBusinessTraffic(t *testing.T) {
	for _, policy := range []DatabaseStartupPolicy{DatabaseStartupLazy, DatabaseStartupDegraded} {
		t.Run(string(policy), func(t *testing.T) {
			manager := db.NewManager("primary")
			t.Cleanup(func() { _ = manager.Close() })
			var available atomic.Bool
			backend := &readinessRuntimeConnection{appFakeManagerConnection: appFakeManagerConnection{identity: db.NewConnectionID("recovery-readiness")}}
			failure := errors.New("启动连接失败")
			if err := manager.RegisterFactory("primary", func() (*db.DB, error) {
				if !available.Load() {
					return nil, failure
				}
				return db.NewDB(backend), nil
			}); err != nil {
				t.Fatal(err)
			}
			app := &App{health: health.NewRegistry(), dbManager: manager, databaseStartupPolicy: policy}
			app.setDatabaseReadinessError(failure)
			app.registerDatabaseReadinessCheck()
			if report := app.health.Readiness(context.Background()); report.Healthy() {
				t.Fatal("连接不可用时不应接收业务流量")
			}
			available.Store(true)
			if report := app.health.Readiness(context.Background()); !report.Healthy() {
				t.Fatalf("没有新业务请求时探针也应重新建立连接: %#v", report)
			}
		})
	}
}
