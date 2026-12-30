package framework

import (
	"errors"
	"log"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/cache"
	cacheDriver "github.com/zhuhanxin0308/thinkgo/v3/cache/driver"
	"github.com/zhuhanxin0308/thinkgo/v3/cookie"
	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"github.com/zhuhanxin0308/thinkgo/v3/filesystem"
	"github.com/zhuhanxin0308/thinkgo/v3/session"
	applicationlog "github.com/zhuhanxin0308/thinkgo/v3/testdata/application/log"
	projectlog "github.com/zhuhanxin0308/thinkgo/v3/testdata/project/log"
	"github.com/zhuhanxin0308/thinkgo/v3/view"
)

// TestResolveServiceUsesStableServiceNames 验证应用通过公开服务名称解析已装配服务。
func TestResolveServiceUsesStableServiceNames(t *testing.T) {
	app := NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })

	tests := []struct {
		name     ServiceName
		expected interface{}
	}{
		{name: ServiceApp, expected: app},
		{name: ServiceContainer, expected: app.container},
		{name: ServiceConfig, expected: app.config},
		{name: ServiceEnv, expected: app.env},
		{name: ServiceRoute, expected: app.route},
		{name: ServiceMiddleware, expected: app.middleware},
	}
	for _, test := range tests {
		actual, err := app.ResolveService(test.name)
		if err != nil {
			t.Fatalf("解析基础服务 %q 失败: %v", test.name, err)
		}
		if actual != test.expected {
			t.Fatalf("服务 %q 未返回容器中的同一实例: expected=%p actual=%p", test.name, test.expected, actual)
		}
	}

	if _, err := app.ResolveService(ServiceCache); !errors.Is(err, ErrServiceNotReady) {
		t.Fatalf("未初始化应用解析运行时服务应返回就绪状态错误，实际为 %v", err)
	}
}

// TestResolveServiceAsChecksServiceType 验证类型安全解析不会静默接受错误的服务类型。
func TestResolveServiceAsChecksServiceType(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	app, err := BuildApp(basePath)
	if err != nil {
		t.Fatalf("构建测试应用失败: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })

	cacheService, err := ResolveServiceAs[*cache.Cache](app, ServiceCache)
	if err != nil {
		t.Fatalf("类型安全解析缓存服务失败: %v", err)
	}
	if cacheService != app.cache {
		t.Fatalf("类型安全解析结果与应用字段不一致: expected=%p actual=%p", app.cache, cacheService)
	}

	if _, err := ResolveServiceAs[*cache.Cache](app, ServiceConfig); !errors.Is(err, ErrServiceTypeMismatch) {
		t.Fatalf("错误服务类型应返回类型不匹配错误，实际为 %v", err)
	}
}

// TestResolveServiceRejectsInvalidState 验证 nil 应用、非法服务名和关闭状态不会继续访问容器。
func TestResolveServiceRejectsInvalidState(t *testing.T) {
	var nilApp *App
	if _, err := nilApp.ResolveService(ServiceConfig); !errors.Is(err, ErrNilApplication) {
		t.Fatalf("nil 应用应返回空应用错误，实际为 %v", err)
	}

	app := NewAppUninitialized(t.TempDir())
	if _, err := app.ResolveService(ServiceName(" ")); !errors.Is(err, ErrInvalidServiceName) {
		t.Fatalf("非法服务名应返回服务名错误，实际为 %v", err)
	}
	if err := app.Close(); err != nil {
		t.Fatalf("关闭测试应用失败: %v", err)
	}
	if _, err := app.ResolveService(ServiceConfig); !errors.Is(err, ErrApplicationClosed) {
		t.Fatalf("关闭应用解析服务应返回应用已关闭错误，实际为 %v", err)
	}
}

type typedServiceProbe struct {
	sequence int
}

// TestTypedServiceBindingLifecycle 验证泛型服务键同时约束名称、工厂返回类型和作用域解析类型。
func TestTypedServiceBindingLifecycle(t *testing.T) {
	app := NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })
	key, err := NewTypedServiceKey[*typedServiceProbe]("request.probe")
	if err != nil {
		t.Fatalf("创建泛型服务键失败: %v", err)
	}
	builds := 0
	if err = BindScopedTyped(app, key, func(_ *Container) (*typedServiceProbe, error) {
		builds++
		return &typedServiceProbe{sequence: builds}, nil
	}); err != nil {
		t.Fatalf("绑定泛型 Scoped 服务失败: %v", err)
	}

	firstScope, err := app.NewScope()
	if err != nil {
		t.Fatalf("创建第一个作用域失败: %v", err)
	}
	defer firstScope.Close()
	first, err := ResolveTyped(firstScope, key)
	if err != nil {
		t.Fatalf("解析泛型 Scoped 服务失败: %v", err)
	}
	again, err := ResolveTyped(firstScope, key)
	if err != nil || again != first {
		t.Fatalf("同一作用域泛型解析未复用实例: first=%p again=%p err=%v", first, again, err)
	}

	secondScope, err := app.NewScope()
	if err != nil {
		t.Fatalf("创建第二个作用域失败: %v", err)
	}
	defer secondScope.Close()
	second, err := ResolveTyped(secondScope, key)
	if err != nil || second == first || second.sequence != 2 {
		t.Fatalf("泛型 Scoped 服务未跨作用域隔离: first=%p second=%p err=%v", first, second, err)
	}
}

// TestTypedServiceBindingRejectsInvalidContracts 验证空名称、零值键、空解析器和错误实例类型都返回稳定错误。
func TestTypedServiceBindingRejectsInvalidContracts(t *testing.T) {
	if _, err := NewTypedServiceKey[string](" invalid "); !errors.Is(err, ErrInvalidServiceName) {
		t.Fatalf("非法泛型服务名必须被拒绝，实际为 %v", err)
	}
	app := NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })
	var zeroKey TypedServiceKey[string]
	if err := InstanceTyped(app, zeroKey, "invalid"); !errors.Is(err, ErrInvalidServiceName) {
		t.Fatalf("零值泛型服务键必须被拒绝，实际为 %v", err)
	}
	key, err := NewTypedServiceKey[string]("typed.value")
	if err != nil {
		t.Fatalf("创建泛型服务键失败: %v", err)
	}
	if err = InstanceTyped(app, key, "ready"); err != nil {
		t.Fatalf("绑定泛型实例失败: %v", err)
	}
	var nilResolver *ContainerScope
	if _, err = ResolveTyped(nilResolver, key); !errors.Is(err, ErrServiceUnavailable) {
		t.Fatalf("类型化空解析器必须被拒绝，实际为 %v", err)
	}
	app.Instance(key.Name(), 42)
	if _, err = ResolveTyped(app, key); !errors.Is(err, ErrServiceTypeMismatch) {
		t.Fatalf("错误泛型实例类型必须被拒绝，实际为 %v", err)
	}
}

// TestTypedServiceMutationReportsLifecycleRejection 验证运行态和关闭态拒绝注册时，泛型接口不会静默返回成功。
func TestTypedServiceMutationReportsLifecycleRejection(t *testing.T) {
	key, err := NewTypedServiceKey[string]("typed.lifecycle")
	if err != nil {
		t.Fatalf("创建泛型服务键失败: %v", err)
	}
	kernel := &blockingAppRunKernel{started: make(chan struct{}), release: make(chan struct{})}
	app := &App{container: NewContainer(), Kernel: kernel}
	runDone := make(chan error, 1)
	go func() { runDone <- app.Run() }()
	<-kernel.started

	if err = InstanceTyped(app, key, "running"); !errors.Is(err, ErrApplicationRunning) {
		t.Fatalf("运行态泛型实例注册应返回 ErrApplicationRunning，实际为 %v", err)
	}
	if err = BindTyped(app, key, func(*Container) (string, error) {
		return "running", nil
	}); !errors.Is(err, ErrApplicationRunning) {
		t.Fatalf("运行态泛型工厂注册应返回 ErrApplicationRunning，实际为 %v", err)
	}

	close(kernel.release)
	if err = <-runDone; err != nil {
		t.Fatalf("应用运行失败: %v", err)
	}
	if err = InstanceTyped(app, key, "closed"); !errors.Is(err, ErrApplicationClosed) {
		t.Fatalf("关闭态泛型实例注册应返回 ErrApplicationClosed，实际为 %v", err)
	}
}

// TestRawServiceAccessRejectsClosedApplication 验证原始容器入口不会在资源关闭后继续解析或创建作用域。
func TestRawServiceAccessRejectsClosedApplication(t *testing.T) {
	app := NewAppUninitialized(t.TempDir())
	if err := app.Instance("lifecycle.value", "ready"); err != nil {
		t.Fatalf("注册测试服务失败: %v", err)
	}
	if err := app.Close(); err != nil {
		t.Fatalf("关闭测试应用失败: %v", err)
	}
	if _, err := app.Make("lifecycle.value"); !errors.Is(err, ErrApplicationClosed) {
		t.Fatalf("关闭态 Make 应返回 ErrApplicationClosed，实际为 %v", err)
	}
	if _, err := app.NewScope(); !errors.Is(err, ErrApplicationClosed) {
		t.Fatalf("关闭态 NewScope 应返回 ErrApplicationClosed，实际为 %v", err)
	}
}

type lookupService[T any] struct{}

func (*lookupService[T]) Register() {}

// 两个清单中的同名服务和使用它们的泛型实例都应可独立寻址。
func TestGetServiceByImportPath(t *testing.T) {
	const module = "github.com/zhuhanxin0308/thinkgo/v3"
	const projectPackage = module + "/testdata/project/log"
	const applicationPackage = module + "/testdata/application/log"
	project, child := &projectlog.Logger{}, &applicationlog.Logger{}
	left, right := &lookupService[projectlog.Logger]{}, &lookupService[applicationlog.Logger]{}
	for _, order := range [][]any{{project, child}, {child, project}} {
		app := NewAppUninitialized(t.TempDir())
		t.Cleanup(func() { _ = app.Close() })
		if err := app.RegisterGlobalComponents(GlobalApplicationComponents{Services: []any{order[0], left}}); err != nil {
			t.Fatal(err)
		}
		if err := app.RegisterApplicationComponents(ApplicationComponents{Services: []any{order[1], right}}); err != nil {
			t.Fatal(err)
		}
		for name, expected := range map[string]any{
			"*log.Logger":                                                      order[0],
			"*" + projectPackage + ".Logger":                                   project,
			"*" + applicationPackage + ".Logger":                               child,
			"*" + module + ".lookupService[" + projectPackage + ".Logger]":     left,
			"*" + module + ".lookupService[" + applicationPackage + ".Logger]": right,
		} {
			if got := app.GetService(name); got != expected {
				t.Errorf("%s 应查到 %T，得到 %T", name, expected, got)
			}
		}
		if app.GetService(project) != project || app.GetService(child) != child {
			t.Fatal("按实例类型查找返回了另一个包的服务")
		}
	}
}

func TestGetServiceDistinguishesShortImportPathAndDisplayName(t *testing.T) {
	// 标准库提供真实单段导入路径；该边界只依赖已登记类型的反射身份。
	project, shortPath := &projectlog.Logger{}, &log.Logger{}
	app := &App{applicationServices: []*applicationServiceProvider{{service: project}, {service: shortPath}}}
	if app.GetService("*log.Logger") != project || app.GetService(`*"log".Logger`) != shortPath {
		t.Fatal("短显示名应保留首项，显式导入路径必须返回指定包的类型")
	}

	// 函数作用域允许在同一包内定义两个同名类型，其限定名称也可能相同。
	first := func() any {
		type Local struct{ projectlog.Logger }
		return &Local{}
	}()
	second := func() any {
		type Local struct{ projectlog.Logger }
		return &Local{}
	}()
	app = &App{applicationServices: []*applicationServiceProvider{{service: first}, {service: second}}}
	if app.GetService(`*"github.com/zhuhanxin0308/thinkgo/v3".Local`) != nil || app.GetService(second) != second {
		t.Fatal("不能将有歧义的限定名解析为另一类型；按实例类型仍应精确命中")
	}
}

type serviceBindingErrorController struct{}

// TestFoundationBindingPropagatesLifecycleRejection 验证基础服务装配不会吞掉容器冻结错误。
func TestFoundationBindingPropagatesLifecycleRejection(t *testing.T) {
	app, release, runDone := runningServiceBindingTestApp(t)

	err := app.bindFoundationServices()
	if !errors.Is(err, ErrApplicationRunning) {
		t.Fatalf("运行态基础服务装配应返回 ErrApplicationRunning，实际为 %v", err)
	}

	close(release)
	if err = <-runDone; err != nil {
		t.Fatalf("结束测试应用失败: %v", err)
	}
}

// TestControllerBindingPropagatesLifecycleRejection 验证控制器工厂装配不会吞掉容器冻结错误。
func TestControllerBindingPropagatesLifecycleRejection(t *testing.T) {
	app := &App{container: NewContainer(), lifecycle: appLifecycle{state: ApplicationStateConstructed}}
	if err := app.RegisterController("Lifecycle", &serviceBindingErrorController{}); err != nil {
		t.Fatalf("注册测试控制器失败: %v", err)
	}
	kernel := &blockingAppRunKernel{started: make(chan struct{}), release: make(chan struct{})}
	app.Kernel = kernel
	runDone := make(chan error, 1)
	go func() { runDone <- app.Run() }()
	<-kernel.started

	err := app.initializeControllerBindings()
	if !errors.Is(err, ErrApplicationRunning) {
		t.Fatalf("运行态控制器装配应返回 ErrApplicationRunning，实际为 %v", err)
	}

	close(kernel.release)
	if err = <-runDone; err != nil {
		t.Fatalf("结束测试应用失败: %v", err)
	}
}

// TestRuntimeProvidersPropagateLifecycleRejection 验证运行时 Provider 无论是否进入退化装配，都保留容器冻结根因。
func TestRuntimeProvidersPropagateLifecycleRejection(t *testing.T) {
	tests := []struct {
		name       string
		initialize func(*App) error
	}{
		{name: "cache", initialize: (&appCacheProvider{}).Initialize},
		{name: "filesystem", initialize: (&appFilesystemProvider{}).Initialize},
		{name: "cookie", initialize: (&appCookieProvider{}).Initialize},
		{name: "database", initialize: (&appDatabaseProvider{}).Initialize},
		{name: "lang", initialize: (&appLangProvider{}).Initialize},
		{name: "log", initialize: (&appLogProvider{}).Initialize},
		{name: "session", initialize: (&appSessionProvider{}).Initialize},
		{name: "view", initialize: (&appViewProvider{}).Initialize},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			app := NewAppUninitialized(t.TempDir())
			app.lifecycle.lock.Lock()
			app.lifecycle.state = ApplicationStateRunning
			app.lifecycle.lock.Unlock()

			err := test.initialize(app)
			if !errors.Is(err, ErrApplicationRunning) {
				t.Fatalf("运行态 %s Provider 应返回 ErrApplicationRunning，实际为 %v", test.name, err)
			}
			if closeErr := app.Close(); closeErr != nil {
				t.Fatalf("关闭 %s Provider 测试应用失败: %v", test.name, closeErr)
			}
		})
	}
}

func runningServiceBindingTestApp(t *testing.T) (*App, chan struct{}, chan error) {
	t.Helper()
	kernel := &blockingAppRunKernel{started: make(chan struct{}), release: make(chan struct{})}
	app := &App{container: NewContainer(), Kernel: kernel, lifecycle: appLifecycle{state: ApplicationStateConstructed}}
	runDone := make(chan error, 1)
	go func() { runDone <- app.Run() }()
	<-kernel.started
	return app, kernel.release, runDone
}

// TestAppCoreFacadesHideContainerDetails 验证业务可以通过 App 直接取得所有
// 核心服务，且 facade 返回的就是应用生命周期管理的实例。
func TestAppCoreFacadesHideContainerDetails(t *testing.T) {
	app := NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })
	app.cache = cache.NewCache(nil, cacheDriver.NewMemory())
	app.filesystem = filesystem.New(map[string]interface{}{})
	app.cookie = &cookie.Cookie{}
	app.session = &session.Session{}
	app.db = &db.DB{}
	app.dbManager = db.NewManager("default")
	app.view = &view.View{}

	if app.Container() != app.container || app.Config() != app.config || app.Env() != app.env || app.Event() != app.event {
		t.Fatal("App 基础服务 facade 未返回应用持有实例")
	}
	if app.Route() != app.routeFacade || app.Middleware() != app.middleware || app.Log() != app.log || app.Lang() != app.lang {
		t.Fatal("App HTTP 与基础设施 facade 未返回应用持有实例")
	}
	if app.Cache() != app.cache || app.Filesystem() != app.filesystem || app.Cookie() != app.cookie || app.Session() != app.session {
		t.Fatal("App 状态服务 facade 未返回应用持有实例")
	}
	if app.DB() != app.db || app.DBManager() != app.dbManager || app.View() != app.view {
		t.Fatal("App 数据库或视图 facade 未返回应用持有实例")
	}
	if app.DebugManager() != app.debug || app.Metrics() != app.metrics || app.Health() != app.health {
		t.Fatal("App 可观测性 facade 未返回应用持有实例")
	}
	if app.Migration() != app.migrations || app.Telemetry() != app.telemetry {
		t.Fatal("App 迁移或链路追踪 facade 未返回应用持有实例")
	}

	withoutDatabase := NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = withoutDatabase.Close() })
	withoutDatabase.dbManager = db.NewManager("default")
	if withoutDatabase.DB() != nil {
		t.Fatal("默认连接不存在时 DB facade 必须返回 nil，而不是泄露管理器错误")
	}

	var nilApp *App
	if nilApp.Container() != nil || nilApp.Config() != nil || nilApp.Env() != nil || nilApp.Event() != nil || nilApp.Route() != nil || nilApp.Middleware() != nil {
		t.Fatal("nil App 基础 facade 必须安全返回 nil")
	}
	if nilApp.Log() != nil || nilApp.Lang() != nil || nilApp.Cache() != nil || nilApp.Filesystem() != nil || nilApp.Cookie() != nil || nilApp.Session() != nil {
		t.Fatal("nil App 状态服务 facade 必须安全返回 nil")
	}
	if nilApp.DB() != nil || nilApp.DBManager() != nil || nilApp.View() != nil || nilApp.DebugManager() != nil || nilApp.Metrics() != nil || nilApp.Health() != nil || nilApp.Migration() != nil || nilApp.Telemetry() != nil {
		t.Fatal("nil App 数据与可观测性 facade 必须安全返回 nil")
	}
}
