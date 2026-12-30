package framework

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/cache"
	cacheDriver "github.com/zhuhanxin0308/thinkgo/v3/cache/driver"
	"github.com/zhuhanxin0308/thinkgo/v3/config"
	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
	"github.com/zhuhanxin0308/thinkgo/v3/metrics"
	"github.com/zhuhanxin0308/thinkgo/v3/middleware"
)

// TestNewAppUninitializedDefersRuntimeAssembly 验证未初始化构造入口不会提前装配运行时资源。
func TestNewAppUninitializedDefersRuntimeAssembly(t *testing.T) {
	app := NewAppUninitialized(t.TempDir())
	if app == nil {
		t.Fatal("未初始化构造入口不应返回 nil")
	}
	t.Cleanup(func() { _ = app.Close() })

	if app.Initialized() {
		t.Fatal("未初始化构造入口不应标记为已初始化")
	}
	if app.State() != ApplicationStateConstructed {
		t.Fatalf("未初始化构造入口状态错误: %v", app.State())
	}
	if app.cache != nil || app.session != nil || app.dbManager != nil {
		t.Fatalf("未初始化构造入口不应装配运行时资源: cache=%v session=%v db=%v", app.cache, app.session, app.dbManager)
	}
}

// TestNewAppBindsFoundationServices 验证构造阶段基础服务具有统一容器身份。
func TestNewAppBindsFoundationServices(t *testing.T) {
	app := NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })

	expected := map[string]interface{}{
		"app":        app,
		"container":  app.container,
		"config":     app.config,
		"env":        app.env,
		"event":      app.event,
		"route":      app.route,
		"middleware": app.middleware,
		"metrics":    app.metrics,
		"health":     app.health,
		"debug":      app.debug,
	}
	for name, expectedInstance := range expected {
		instance, err := app.Make(name)
		if err != nil {
			t.Fatalf("解析基础服务 %q 失败: %v", name, err)
		}
		if instance != expectedInstance {
			t.Fatalf("基础服务 %q 与 App 字段不一致: expected=%p actual=%p", name, expectedInstance, instance)
		}
	}
}

// TestNewAppUninitializedDoesNotCreateLogDriver 验证未初始化构造入口不会提前创建文件日志资源。
func TestNewAppUninitializedDoesNotCreateLogDriver(t *testing.T) {
	basePath := t.TempDir()
	app := NewAppUninitialized(basePath)
	t.Cleanup(func() { _ = app.Close() })

	app.log.Info("构造阶段日志占位测试")
	if err := app.log.Flush(context.Background()); err != nil {
		t.Fatalf("刷新构造阶段日志失败: %v", err)
	}
	logPath := filepath.Join(basePath, "runtime", "log")
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("未初始化应用不应提前创建日志目录，实际错误为 %v", err)
	}
}

// TestBuildAppRejectsInitializationFailure 验证显式构建失败时不会返回半初始化应用对象。
func TestBuildAppRejectsInitializationFailure(t *testing.T) {
	basePath := t.TempDir()
	configPath := filepath.Join(basePath, "config")
	if err := os.MkdirAll(configPath, 0o700); err != nil {
		t.Fatalf("创建测试配置目录失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configPath, "cache.json"), []byte(`{"default":"missing","stores":{}}`), 0o600); err != nil {
		t.Fatalf("写入非法缓存配置失败: %v", err)
	}

	app, err := BuildApp(basePath)
	if app != nil {
		t.Fatal("显式构建失败时不应返回半初始化应用对象")
	}
	if err == nil || !strings.Contains(err.Error(), "缓存配置") {
		t.Fatalf("显式构建应返回缓存配置错误，实际为 %v", err)
	}
}

// TestBuildAppReturnsInitializedApplication 验证显式构建成功后返回完整初始化应用。
func TestBuildAppReturnsInitializedApplication(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)

	app, err := BuildApp(basePath)
	if err != nil {
		t.Fatalf("显式构建应用失败: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })

	if !app.Initialized() {
		t.Fatal("显式构建成功后应用应标记为已初始化")
	}
	if app.State() != ApplicationStateInitialized {
		t.Fatalf("显式构建成功后应用状态错误: %v", app.State())
	}
}

// TestAppStructDecomposedByResponsibility 验证 App 按单一职责拆分为内嵌状态组件且保持原有访问契约。
func TestAppStructDecomposedByResponsibility(t *testing.T) {
	appType := reflect.TypeFor[App]()
	expectedEmbedded := []string{
		"appMetadataState",
		"appServiceHolders",
		"appStartupState",
		"appRegistrationState",
		"appRuntimePolicyState",
		"appDatabaseRuntimeState",
	}
	for _, name := range expectedEmbedded {
		field, ok := appType.FieldByName(name)
		if !ok || !field.Anonymous {
			t.Fatalf("App 缺少内嵌职责组件 %s: ok=%t field=%+v", name, ok, field)
		}
	}

	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	app := mustBuildTestConsoleApp(t, basePath)
	t.Cleanup(func() { _ = app.Close() })

	if app.container == nil || app.config == nil || app.env == nil || app.log == nil || app.route == nil {
		t.Fatal("App 服务持有组件未完成装配")
	}
	if !app.RunningInConsole() || !app.skipDatabaseInit || app.State() != ApplicationStateInitialized {
		t.Fatalf("App 元数据与生命周期组件状态异常: console=%t skipDB=%t state=%s", app.RunningInConsole(), app.skipDatabaseInit, app.State())
	}

	params, err := readDatabaseParams(map[string]string{"sslmode": "verify-full"})
	if err != nil || params["sslmode"] != "verify-full" {
		t.Fatalf("readDatabaseParams 未支持强类型 map[string]string: params=%v err=%v", params, err)
	}
	if _, err := readDatabaseParams(map[string]string{" ": "invalid"}); err == nil || !reflect.DeepEqual(err != nil, true) {
		t.Fatalf("readDatabaseParams 应拒绝空白键: %v", err)
	}
	if empty, err := readDatabaseParams(map[string]string{}); err != nil || empty != nil {
		t.Fatalf("readDatabaseParams 空 map[string]string 应返回 nil: %v %v", empty, err)
	}
	cfg, err := readDatabaseConfig(map[string]interface{}{
		"type":     "pgsql",
		"hostname": "127.0.0.1",
		"database": "app",
		"params":   map[string]string{"sslmode": "verify-full"},
	})
	if err != nil || cfg.Params["sslmode"] != "verify-full" || cfg.TimestampValueType != db.TimestampValueTypeUnix {
		t.Fatalf("readDatabaseConfig 未正确处理 map[string]string params: cfg=%+v err=%v", cfg, err)
	}
}

// TestApplicationAssemblyUsesContainerServices 验证应用装配阶段使用容器中的服务实例。
func TestApplicationAssemblyUsesContainerServices(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	app := NewAppUninitialized(basePath)
	t.Cleanup(func() { _ = app.Close() })

	replacement := middleware.NewPipeline()
	app.Instance(string(ServiceMiddleware), replacement)
	if err := app.Initialize(); err != nil {
		t.Fatalf("初始化测试应用失败: %v", err)
	}

	if replacement.ResolveAlias("recovery") == nil {
		t.Fatal("应用装配应把 recovery 中间件注册到容器解析出的中间件管线")
	}
	if app.middleware != replacement {
		t.Fatal("显式替换后的中间件服务应与应用内部快照保持一致")
	}
}

// TestApplicationClosesEveryReplacedResource 验证多次替换也释放中间实例，不依赖 Provider 留下最初指针。
func TestApplicationClosesEveryReplacedResource(t *testing.T) {
	app := &App{container: NewContainer()}
	registerAppShutdownProviders(t, app, &appCacheProvider{})
	var drivers []*appRunCacheDriver
	for index := 0; index < 3; index++ {
		driver := &appRunCacheDriver{Memory: cacheDriver.NewMemory()}
		drivers = append(drivers, driver)
		if err := app.Instance(serviceKeyCache, cache.NewCache(nil, driver)); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	for index, driver := range drivers {
		if driver.closes != 1 {
			t.Fatalf("第 %d 个资源关闭次数为 %d", index, driver.closes)
		}
	}
}

// TestApplicationResolutionEntrancesAgree 验证必需兼容入口与类型化入口共享状态错误语义。
func TestApplicationResolutionEntrancesAgree(t *testing.T) {
	app := &App{container: NewContainer()}
	key, err := NewTypedServiceKey[*int]("missing")
	if err != nil {
		t.Fatal(err)
	}
	_, makeErr := app.Make("missing")
	_, typedErr := ResolveTyped(app, key)
	_, serviceErr := app.ResolveService("missing")
	for _, result := range []error{makeErr, typedErr, serviceErr} {
		if !errors.Is(result, ErrServiceNotReady) {
			t.Fatalf("应用解析入口错误语义不一致: %v", result)
		}
	}
}

// TestShutdownDoesNotResolveUnusedLazyDatabase 验证关闭期间不会执行从未使用的数据库工厂。
func TestShutdownDoesNotResolveUnusedLazyDatabase(t *testing.T) {
	container := NewContainer()
	calls := 0
	container.Bind(serviceKeyDB, func() (*db.DB, error) {
		calls++
		return nil, db.ErrDatabaseUnavailable
	})
	app := &App{container: container}
	if err := (&appDatabaseProvider{}).Shutdown(app); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("关闭操作触发了 %d 次惰性数据库连接", calls)
	}
	created := &db.DB{}
	container.Instance(serviceKeyDB, created)
	if got, exists := container.LookupInstance(serviceKeyDB); !exists || got != created {
		t.Fatal("关闭阶段遗漏了已创建的实例")
	}
}

// TestRuntimeMetricsFollowsFinalConfiguration 验证最终关闭配置也关闭采集器，不能保留先前开启状态。
func TestRuntimeMetricsFollowsFinalConfiguration(t *testing.T) {
	app := &App{config: config.NewConfig(), metrics: metrics.NewRegistry()}
	for _, enabled := range []bool{true, false, true} {
		if err := app.config.Set("app.metrics_enable", enabled); err != nil {
			t.Fatal(err)
		}
		app.applyApplicationRuntimeConfig()
		if app.metrics.Enabled() != enabled || app.metricsEnabled != enabled {
			t.Fatalf("最终开关与实际采集状态不一致: 期望 %t，实际 %t", enabled, app.metrics.Enabled())
		}
	}
}

type batch5SQLConnector struct {
	pingErr error
	closed  *atomic.Int32
}

func (c batch5SQLConnector) Open(string) (driver.Conn, error) {
	return batch5SQLConn(c), nil
}

func (c batch5SQLConnector) Connect(context.Context) (driver.Conn, error) {
	if c.pingErr != nil {
		return nil, c.pingErr
	}
	return batch5SQLConn(c), nil
}

func (c batch5SQLConnector) Driver() driver.Driver { return c }

type batch5SQLConn struct {
	pingErr error
	closed  *atomic.Int32
}

func (c batch5SQLConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unsupported") }
func (c batch5SQLConn) Begin() (driver.Tx, error)           { return nil, errors.New("unsupported") }
func (c batch5SQLConn) Close() error {
	if c.closed != nil {
		c.closed.Add(1)
	}
	return nil
}
func (c batch5SQLConn) Ping(context.Context) error { return c.pingErr }

func newBatch5StubDatabase(t *testing.T, pingErr error) (*db.DB, *atomic.Int32) {
	t.Helper()
	closed := &atomic.Int32{}
	raw := sql.OpenDB(batch5SQLConnector{pingErr: pingErr, closed: closed})
	return db.NewDB(db.NewSQLConnection(raw, &builder.Sqlite{})), closed
}

func writeBatch5BaseConfigs(t *testing.T, basePath, appJSON string) {
	t.Helper()
	configDir := filepath.Join(basePath, "config")
	if err := os.MkdirAll(configDir, 0o750); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"app.json":    appJSON,
		"cache.json":  `{"default":"memory","stores":{"memory":{"type":"memory"}}}`,
		"log.json":    `{"close":true,"default":"file","channels":{"file":{"type":"file","path":"runtime/log"}}}`,
		"cookie.json": `{"secret":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}`,
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(configDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAppBatch5RuntimePathsSkipCacheAndUseDatabase(t *testing.T) {
	var nilApp *App
	if nilApp.ProjectRuntimePath() != "" || nilApp.NativeApplicationPath("index") != "" {
		t.Fatal("nil App 路径辅助方法应返回空串")
	}
	nilApp.SkipConfigurationCache()
	if err := nilApp.UseDatabase(nil); !errors.Is(err, ErrNilApplication) {
		t.Fatalf("nil App UseDatabase 应返回 ErrNilApplication: %v", err)
	}

	basePath := t.TempDir()
	for _, sub := range []string{"index", "admin"} {
		if err := os.MkdirAll(filepath.Join(basePath, "app", sub), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	writeBatch5BaseConfigs(t, basePath, `{"app_name":"from-source","app_env":"test"}`)
	for _, broken := range []string{
		filepath.Join(basePath, "runtime", "config.json"),
		filepath.Join(basePath, "runtime", "index", "config.json"),
		filepath.Join(basePath, "runtime", "admin", "config.json"),
	} {
		if err := os.MkdirAll(filepath.Dir(broken), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(broken, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	app := NewConsoleAppUninitialized(basePath)
	t.Cleanup(func() { _ = app.Close() })
	noop := func(*App) error { return nil }
	if err := app.RegisterApplications(noop,
		ApplicationDefinition{Name: "index", Register: noop},
		ApplicationDefinition{Name: "admin", Register: noop},
	); err != nil {
		t.Fatal(err)
	}
	app.SkipConfigurationCache()
	if err := app.Initialize(); err != nil {
		t.Fatalf("SkipConfigurationCache 后损坏的根/子缓存不应阻断启动: %v", err)
	}
	if got, want := app.ProjectRuntimePath(), filepath.Join(basePath, "runtime"); got != want {
		t.Fatalf("ProjectRuntimePath 错误: got=%q want=%q", got, want)
	}
	if got, want := app.NativeApplicationPath("admin"), filepath.Join(basePath, "app", "admin"); got != want {
		t.Fatalf("NativeApplicationPath(admin) 错误: got=%q want=%q", got, want)
	}
	if got, want := app.NativeApplicationPath("index"), filepath.Join(basePath, "app", "index"); got != want {
		t.Fatalf("NativeApplicationPath(index) 错误: got=%q want=%q", got, want)
	}
	if got, want := app.NativeApplicationPath(""), filepath.Join(basePath, "app", "index"); got != want {
		t.Fatalf("NativeApplicationPath(\"\") 错误: got=%q want=%q", got, want)
	}
	children, err := app.BuildApplications()
	if err != nil {
		t.Fatal(err)
	}
	if err := children["admin"].Initialize(); err != nil {
		t.Fatalf("子应用应继承 SkipConfigurationCache 忽略损坏缓存: %v", err)
	}

	// 验证 UseDatabase 的空连接、重复注入、与 database.connections 冲突及 required 策略探针失败。
	dbBase := t.TempDir()
	writeBatch5BaseConfigs(t, dbBase, `{"app_env":"test","database_startup_policy":"required"}`)
	withBadPing := NewApp(dbBase)
	if err := withBadPing.UseDatabase(nil); !errors.Is(err, db.ErrDatabaseUnavailable) {
		t.Fatalf("nil 数据库应返回 ErrDatabaseUnavailable: %v", err)
	}
	failingDB, _ := newBatch5StubDatabase(t, errors.New("ping down"))
	if err := withBadPing.UseDatabase(failingDB); err != nil {
		t.Fatalf("首次 UseDatabase 应成功: %v", err)
	}
	extraDB, extraClosed := newBatch5StubDatabase(t, nil)
	if err := withBadPing.UseDatabase(extraDB); !errors.Is(err, ErrDuplicateRegistration) {
		t.Fatalf("重复 UseDatabase 应被拒绝: %v", err)
	}
	_ = extraDB.Close()
	_ = extraClosed
	if err := withBadPing.Initialize(); err == nil {
		t.Fatal("required 策略下显式注入不可达数据库应阻止启动")
	}
	_ = withBadPing.Close()

	conflictBase := t.TempDir()
	writeBatch5BaseConfigs(t, conflictBase, `{"app_env":"test"}`)
	if err := os.WriteFile(filepath.Join(conflictBase, "config", "database.json"), []byte(`{"default":"sqlite","connections":{"sqlite":{"type":"sqlite","database":":memory:"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	conflictApp := NewApp(conflictBase)
	conflictDB, _ := newBatch5StubDatabase(t, nil)
	if err := conflictApp.UseDatabase(conflictDB); err != nil {
		t.Fatal(err)
	}
	if err := conflictApp.Initialize(); !errors.Is(err, db.ErrInvalidDatabaseConfig) {
		t.Fatalf("UseDatabase 与 database.connections 并存应报配置冲突: %v", err)
	}
	_ = conflictApp.Close()
}
