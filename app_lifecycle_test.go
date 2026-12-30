package framework

import (
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/health"
)

// TestApplicationStateStringIsStable 验证所有生命周期阶段都有稳定、可诊断文本。
func TestApplicationStateStringIsStable(t *testing.T) {
	expected := map[ApplicationState]string{
		ApplicationStateInvalid:      "invalid",
		ApplicationStateConstructed:  "constructed",
		ApplicationStateInitializing: "initializing",
		ApplicationStateInitialized:  "initialized",
		ApplicationStateBooting:      "booting",
		ApplicationStateRunning:      "running",
		ApplicationStateClosing:      "closing",
		ApplicationStateClosed:       "closed",
		ApplicationStateFailed:       "failed",
		ApplicationStateDraining:     "draining",
		ApplicationState(255):        "unknown",
	}
	for state, text := range expected {
		if actual := state.String(); actual != text {
			t.Errorf("生命周期状态 %d 文本错误: actual=%q expected=%q", state, actual, text)
		}
	}
	if (*App)(nil).State() != ApplicationStateInvalid {
		t.Fatal("nil App 状态必须为 invalid")
	}
}

// lifecycleBootProbeProvider 记录失败应用是否仍然绕过闭锁进入 Boot。
type lifecycleBootProbeProvider struct {
	bootCount atomic.Int32
}

func (*lifecycleBootProbeProvider) Register(*App) error { return nil }

func (provider *lifecycleBootProbeProvider) Boot(*App) error {
	provider.bootCount.Add(1)
	return nil
}

// lifecycleBlockingBootProvider 暴露 Provider Boot 进入点，用于验证
// 项目初始化不会与 Provider 阶段交叉执行。
type lifecycleBlockingBootProvider struct {
	started chan struct{}
	release chan struct{}
}

func (*lifecycleBlockingBootProvider) Register(*App) error { return nil }

func (provider *lifecycleBlockingBootProvider) Boot(*App) error {
	close(provider.started)
	<-provider.release
	return nil
}

// lifecycleReadyKernel 验证 App.Run 在进入内核前已经完成完整初始化。
type lifecycleReadyKernel struct {
	app    *App
	called atomic.Bool
}

func (kernel *lifecycleReadyKernel) Run() error {
	kernel.called.Store(true)
	if !kernel.app.Initialized() {
		return errors.New("内核观察到未初始化应用")
	}
	if kernel.app.State() != ApplicationStateRunning {
		return fmt.Errorf("内核观察到错误状态: %s", kernel.app.State())
	}
	if _, err := kernel.app.ResolveService(ServiceCache); err != nil {
		return fmt.Errorf("内核未取得初始化后的缓存服务: %w", err)
	}
	return nil
}

// TestBootProvidersCannotBypassFailedInitialization 验证初始化失败形成稳定闭锁，
// 后续直接调用 BootProviders 也不得启动 Provider 或覆盖 Failed 状态。
func TestBootProvidersCannotBypassFailedInitialization(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	wantErr := errors.New("应用加载失败")
	app := NewConsoleAppUninitialized(basePath)
	provider := &lifecycleBootProbeProvider{}
	if err := app.RegisterProvider(provider); err != nil {
		t.Fatalf("注册启动探针 Provider 失败: %v", err)
	}
	if err := app.RegisterApplicationLoader(func(*App) error { return wantErr }); err != nil {
		t.Fatalf("注册失败应用加载器失败: %v", err)
	}

	if err := app.Initialize(); !errors.Is(err, wantErr) {
		t.Fatalf("初始化应返回应用加载错误，实际为 %v", err)
	}
	if app.State() != ApplicationStateFailed {
		t.Fatalf("初始化失败后状态应保持 Failed，实际为 %s", app.State())
	}
	bootErr := app.BootProviders()
	if !errors.Is(bootErr, wantErr) || !errors.Is(bootErr, ErrApplicationFailed) {
		t.Fatalf("Failed 应用不得绕过闭锁启动 Provider，实际为 %v", bootErr)
	}
	if provider.bootCount.Load() != 0 {
		t.Fatalf("Failed 应用不应执行 Provider Boot，实际为 %d", provider.bootCount.Load())
	}
	if app.State() != ApplicationStateFailed {
		t.Fatalf("Boot 尝试后 Failed 状态不得被覆盖，实际为 %s", app.State())
	}
	if err := app.Close(); err != nil {
		t.Fatalf("关闭失败应用失败: %v", err)
	}
}

// TestAppRunEnsuresReadyBeforeKernel 验证 App.Run 不再只启动 Provider，
// 而是在调用真实内核前完成配置和运行时服务初始化。
func TestAppRunEnsuresReadyBeforeKernel(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	app := NewConsoleAppUninitialized(basePath)
	kernel := &lifecycleReadyKernel{app: app}
	app.Kernel = kernel

	if err := app.Run(); err != nil {
		t.Fatalf("完整应用运行失败: %v", err)
	}
	if !kernel.called.Load() {
		t.Fatal("App.Run 未调用应用内核")
	}
	if app.State() != ApplicationStateClosed {
		t.Fatalf("App.Run 返回后应完成资源关闭，实际为 %s", app.State())
	}
}

// TestInitializeDoesNotOverlapProviderBoot 验证公开 Initialize 与 BootProviders
// 共享同一转换锁：未初始化项目应用调用 BootProviders 会先在同一转换锁内完成 Initialize，
// 后续并发 Initialize 不会与 Provider Boot 交叉，也不会因跳过初始化锁死生命周期。
func TestInitializeDoesNotOverlapProviderBoot(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	app := NewConsoleAppUninitialized(basePath)
	provider := &lifecycleBlockingBootProvider{started: make(chan struct{}), release: make(chan struct{})}
	if err := app.RegisterProvider(provider); err != nil {
		t.Fatalf("注册阻塞 Provider 失败: %v", err)
	}
	bootDone := make(chan error, 1)
	go func() { bootDone <- app.BootProviders() }()
	<-provider.started
	initializeDone := make(chan error, 1)
	initializeStarted := make(chan struct{})
	go func() {
		close(initializeStarted)
		initializeDone <- app.Initialize()
	}()
	<-initializeStarted
	overlapped := false
	deadline := time.NewTimer(100 * time.Millisecond)
	poll := time.NewTicker(time.Millisecond)

observationLoop:
	for {
		select {
		case <-poll.C:
			if app.State() == ApplicationStateInitializing {
				overlapped = true
				break observationLoop
			}
		case <-deadline.C:
			break observationLoop
		}
	}
	poll.Stop()
	deadline.Stop()
	close(provider.release)
	bootErr := <-bootDone
	initializeErr := <-initializeDone

	if overlapped {
		t.Fatal("Initialize 不得在 Provider Boot 完成前进入 Initializing")
	}
	if bootErr != nil {
		t.Fatalf("BootProviders 应先完成项目初始化并正常启动，实际为 %v", bootErr)
	}
	if initializeErr != nil {
		t.Fatalf("BootProviders 已完成初始化后重复 Initialize 应幂等成功，实际为 %v", initializeErr)
	}
	if app.State() != ApplicationStateInitialized {
		t.Fatalf("串行完成后应保持 Initialized，实际为 %s", app.State())
	}
	if err := app.EnsureReady(); err != nil {
		t.Fatalf("BootProviders 后调用 EnsureReady 不应失败: %v", err)
	}
	if err := app.Close(); err != nil {
		t.Fatalf("关闭转换串行测试应用失败: %v", err)
	}
}

// TestUninitializedAppBootCompletesInitializeAndPreservesEnsureReady 验证未初始化应用直接调用
// Boot / BootProviders 时自动先执行 Initialize，后续 EnsureReady 与核心服务解析全部正常。
func TestUninitializedAppBootCompletesInitializeAndPreservesEnsureReady(t *testing.T) {
	for _, tc := range []struct {
		name      string
		construct func(basePath ...string) *App
		useBoot   bool
	}{
		{name: "ConsoleApp/Boot", construct: NewConsoleAppUninitialized, useBoot: true},
		{name: "ConsoleApp/BootProviders", construct: NewConsoleAppUninitialized, useBoot: false},
		{name: "App/Boot", construct: NewAppUninitialized, useBoot: true},
		{name: "App/BootProviders", construct: NewAppUninitialized, useBoot: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			basePath := t.TempDir()
			writeTestAppConfigFiles(t, basePath)
			app := tc.construct(basePath)
			t.Cleanup(func() { _ = app.Close() })

			var err error
			if tc.useBoot {
				err = app.Boot()
			} else {
				err = app.BootProviders()
			}
			if err != nil {
				t.Fatalf("未初始化应用调用启动入口失败: %v", err)
			}
			if !app.Initialized() || app.State() != ApplicationStateInitialized {
				t.Fatalf("Boot 后应用必须完成初始化: initialized=%t state=%s", app.Initialized(), app.State())
			}
			if err := app.EnsureReady(); err != nil {
				t.Fatalf("Boot 后调用 EnsureReady 不应锁死或失败: %v", err)
			}
			for _, service := range []ServiceName{ServiceConfig, ServiceLog, ServiceCache} {
				if resolved, resolveErr := app.ResolveService(service); resolveErr != nil || resolved == nil {
					t.Fatalf("解析核心服务 %q 失败: resolved=%v err=%v", service, resolved, resolveErr)
				}
			}
		})
	}

	// 缺少有效配置目录的未初始化应用直接 Boot 应失败闭锁，不得假装 Initialized。
	invalidApp := NewConsoleAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = invalidApp.Close() })
	if err := invalidApp.Boot(); err == nil || invalidApp.State() != ApplicationStateFailed {
		t.Fatalf("无效项目直接 Boot 应进入 Failed 状态: state=%s err=%v", invalidApp.State(), err)
	}
}

// TestRunLeaseReferenceCountingAndNilSafety 验证嵌套宿主共享 Running，
// 最后一个租约释放前不允许关闭，且新公开 API 保持 nil 安全。
func TestRunLeaseReferenceCountingAndNilSafety(t *testing.T) {
	var nilApp *App
	if err := nilApp.EnsureReady(); !errors.Is(err, ErrNilApplication) {
		t.Fatalf("nil App.EnsureReady 应返回 ErrNilApplication，实际为 %v", err)
	}
	if lease, err := nilApp.AcquireRunLease(); lease != nil || !errors.Is(err, ErrNilApplication) {
		t.Fatalf("nil App.AcquireRunLease 返回错误: lease=%#v err=%v", lease, err)
	}
	var nilLease *RunLease
	nilLease.Release()

	app := &App{}
	first, err := app.AcquireRunLease()
	if err != nil {
		t.Fatalf("获取首个运行租约失败: %v", err)
	}
	second, err := app.AcquireRunLease()
	if err != nil {
		first.Release()
		t.Fatalf("获取嵌套运行租约失败: %v", err)
	}
	first.Release()
	first.Release()
	if app.State() != ApplicationStateRunning {
		t.Fatalf("首个租约释放后嵌套宿主应保持 Running，实际为 %s", app.State())
	}
	if err := app.Close(); !errors.Is(err, ErrApplicationRunning) {
		t.Fatalf("仍有租约时 Close 应返回 ErrApplicationRunning，实际为 %v", err)
	}
	second.Release()
	if app.State() != ApplicationStateInitialized {
		t.Fatalf("最后一个租约释放后应回到 Initialized，实际为 %s", app.State())
	}
	if err := app.Close(); err != nil {
		t.Fatalf("租约全部释放后关闭应用失败: %v", err)
	}
}

type delayedRegistration struct {
	*blockingProvider
	failure error
}

func (p *delayedRegistration) Register(app *App) error {
	if err := p.blockingProvider.Register(app); err != nil {
		return err
	}
	return p.failure
}

// TestRegistrationFailureWhileStarting 让注册失败精确落在启动方等待期间，
// 确保所有入口都能感知原始错误，且不会在半装配状态下运行。
func TestRegistrationFailureWhileStarting(t *testing.T) {
	for _, entry := range []string{"boot", "lease", "run", "success"} {
		t.Run(entry, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				writeTestAppConfigFiles(t, dir)
				app, err := BuildConsoleApp(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer app.Close()
				probe := &lifecycleBootProbeProvider{}
				if err := app.RegisterProvider(probe); err != nil {
					t.Fatal(err)
				}
				kernel := &lifecycleReadyKernel{app: app}
				app.Kernel = kernel
				p := &delayedRegistration{blockingProvider: newBlockingProvider()}
				if entry != "success" {
					p.failure = errors.New("注册未完成")
				}
				registered := make(chan error, 1)
				go func() { registered <- app.RegisterProvider(p) }()
				<-p.registerStarted
				started := make(chan error, 1)
				var lease *RunLease
				go func() {
					switch entry {
					case "boot":
						started <- app.BootProviders()
					case "run":
						started <- app.Run()
					default:
						var e error
						lease, e = app.AcquireRunLease()
						started <- e
					}
				}()
				synctest.Wait()
				close(p.allowRegisterFinish)
				regErr, startErr := <-registered, <-started
				if lease != nil {
					defer lease.Release()
				}
				if !errors.Is(regErr, p.failure) {
					t.Fatalf("注册错误 %v", regErr)
				}
				if p.failure == nil {
					if startErr != nil || lease == nil || probe.bootCount.Load() != 1 {
						t.Fatalf("正常注册后启动失败 %v", startErr)
					}
					return
				}
				if !errors.Is(startErr, p.failure) || !errors.Is(app.StartupError(), p.failure) || lease != nil || probe.bootCount.Load() != 0 || kernel.called.Load() {
					t.Fatalf("注册失败后仍启动或丢失错误，入口 %s，状态 %v，启动错误 %v，Boot 次数 %d", entry, app.State(), startErr, probe.bootCount.Load())
				}
				if app.EnsureReady() == nil {
					t.Fatal("注册失败后仍报告就绪")
				}
			})
		})
	}
}

const drainTestWaitLimit = 2 * time.Second

func runDrainTestOperation(operation func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- operation() }()
	return done
}

func awaitDrainTestOperation(t *testing.T, stage string, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(drainTestWaitLimit):
		t.Fatalf("%s 超时", stage)
		return nil
	}
}

// TestApplicationDrainingPreservesActiveDependencies 验证等待和重试窗口内的准入、探针及服务边界。
func TestApplicationDrainingPreservesActiveDependencies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		child := &App{container: NewContainer(), lifecycle: appLifecycle{state: ApplicationStateInitialized, initialized: true}}
		root := &App{applicationCatalog: &applicationCatalog{
			built: true, names: []string{"child"}, applications: map[string]*App{"child": child},
		}}
		const key = "worker"
		worker := new(int)
		if err := child.initializeProviders(); err != nil {
			t.Fatal(err)
		}
		if err := child.Instance(key, worker); err != nil {
			t.Fatal(err)
		}
		probes := health.NewRegistry()
		child.registerStartupReadinessCheckTo(probes)
		if status := probes.Readiness(t.Context()).HTTPStatus(); status != http.StatusOK {
			t.Fatalf("停机前应就绪，得到 %d", status)
		}
		task, err := child.AcquireRequestTask(1, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer task.Release()
		result := make(chan error, 1)
		go func() { result <- root.Close() }()
		synctest.Wait()
		checkDraining := func(app *App) {
			t.Helper()
			if state := app.State().String(); state != "draining" {
				t.Errorf("请求入口封闭后的状态为 %s，期望 draining", state)
			}
			if task, err := app.AcquireRequestTask(1, time.Second); !errors.Is(err, ErrApplicationClosed) {
				task.Release()
				t.Errorf("排空时接纳了业务请求: %v", err)
			}
			if task, err := app.AcquireOperationalRequestTask(time.Second); !errors.Is(err, ErrApplicationClosed) {
				task.Release()
				t.Errorf("排空时接纳了运维请求: %v", err)
			}
		}
		checkDraining(root)
		checkDraining(child)
		if status := probes.Readiness(t.Context()).HTTPStatus(); status != http.StatusServiceUnavailable {
			t.Errorf("排空中的就绪探针应返回 503，得到 %d", status)
		}
		if status := probes.Liveness().HTTPStatus(); status != http.StatusOK {
			t.Errorf("排空中的进程仍然存活，得到 %d", status)
		}
		if err := <-result; !errors.Is(err, ErrRequestTasksPending) {
			t.Fatalf("排空超时未保留错误类型: %v", err)
		}
		for _, app := range []*App{root, child} {
			checkDraining(app)
			if err := app.EnsureReady(); !errors.Is(err, ErrApplicationClosed) {
				t.Errorf("排空超时后仍可就绪: %v", err)
			}
			if err := app.BootProviders(); !errors.Is(err, ErrApplicationClosed) {
				t.Errorf("排空超时后仍可启动 Provider: %v", err)
			}
			if lease, err := app.AcquireRunLease(); !errors.Is(err, ErrApplicationClosed) {
				lease.Release()
				t.Errorf("排空超时后仍可取得运行租约: %v", err)
			}
		}
		if err := child.Initialize(); !errors.Is(err, ErrApplicationClosed) {
			t.Errorf("排空后仍能通过初始化入口: %v", err)
		}
		var order []string
		provider := &initializationStageProvider{name: "late", order: &order}
		if err := child.RegisterProvider(provider); !errors.Is(err, ErrProviderRegistrationClosed) || len(order) != 0 {
			t.Errorf("排空后仍执行迟到的 Provider 注册或初始化: 调用=%v 错误=%v", order, err)
		}
		service := &stagedApplicationService{}
		if err := child.Register(service); !errors.Is(err, ErrProviderRegistrationClosed) || service.registered.Load() != 0 || service.initialized.Load() != 0 {
			t.Errorf("排空后仍执行应用服务注册或初始化: 错误=%v", err)
		}
		if err := child.Instance(key, new(int)); !errors.Is(err, ErrApplicationClosed) {
			t.Errorf("排空时仍可替换在途任务依赖: %v", err)
		}
		if got, err := child.ResolveService(key); err != nil || got != worker {
			t.Fatalf("在途任务丢失已有依赖: 实例=%v 错误=%v", got, err)
		}
		scope, err := child.NewScope()
		if err != nil {
			t.Fatal(err)
		}
		if got, err := scope.Make(key); err != nil || got != worker {
			t.Errorf("在途任务无法从作用域解析依赖: 实例=%v 错误=%v", got, err)
		}
		if err := scope.Close(); err != nil {
			t.Fatal(err)
		}
		task.Release()
		if err := root.Close(); err != nil {
			t.Fatal(err)
		}
		if root.State() != ApplicationStateClosed || child.State() != ApplicationStateClosed {
			t.Errorf("重试后应用未关闭: 根=%s 子=%s", root.State(), child.State())
		}
		if _, err := child.ResolveService(key); !errors.Is(err, ErrApplicationClosed) {
			t.Errorf("释放资源后仍能解析依赖: %v", err)
		}
	})
}

// TestApplicationDrainingWaitsForOwnedRunLease 验证子应用的既有运行租约保留根应用的重试机会。
func TestApplicationDrainingWaitsForOwnedRunLease(t *testing.T) {
	child := &App{}
	root := &App{applicationCatalog: &applicationCatalog{
		built: true, names: []string{"child"}, applications: map[string]*App{"child": child},
	}}
	lease, err := child.AcquireRunLease()
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	if err := root.Close(); !errors.Is(err, ErrApplicationRunning) {
		t.Fatalf("子应用的运行租约必须阻止关闭: %v", err)
	}
	if root.State().String() != "draining" || child.State().String() != "draining" {
		t.Errorf("持有租约时应保留资源等待重试: 根=%s 子=%s", root.State(), child.State())
	}
	if nested, err := child.AcquireRunLease(); !errors.Is(err, ErrApplicationClosed) {
		nested.Release()
		t.Errorf("子应用排空后仍能续租: %v", err)
	}
	lease.Release()
	if err := root.Close(); err != nil || root.State() != ApplicationStateClosed || child.State() != ApplicationStateClosed {
		t.Fatalf("释放运行租约后未能关闭全部应用: 根=%s 子=%s 错误=%v", root.State(), child.State(), err)
	}
}

// TestApplicationDrainingRejectsStartupBeforeTasksFinish 验证在途任务检查启动入口不会耗尽自己的关闭预算。
func TestApplicationDrainingRejectsStartupBeforeTasksFinish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app := &App{}
		task, err := app.AcquireRequestTask(1, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer task.Release()
		closeDone := make(chan error, 1)
		go func() { closeDone <- app.Close() }()
		synctest.Wait()
		// 已通过锁前检查的启动者也必须能立即拿锁复查，不能由手里的任务阻塞自己。
		if !app.lifecycle.transitionLock.TryLock() {
			t.Fatal("关闭正在等待任务时仍持有转换锁")
		}
		err = app.ensureReadyLocked()
		app.lifecycle.transitionLock.Unlock()
		if !errors.Is(err, ErrApplicationClosed) {
			t.Fatalf("已排队的启动者未在锁内识别关闭: %v", err)
		}
		for _, start := range []func() error{app.Initialize, app.EnsureReady, app.BootProviders, app.Run} {
			if err := start(); !errors.Is(err, ErrApplicationClosed) {
				t.Errorf("准入封闭后启动入口未返回关闭错误: %v", err)
			}
		}
		if lease, err := app.AcquireRunLease(); !errors.Is(err, ErrApplicationClosed) {
			lease.Release()
			t.Errorf("准入封闭后获得新运行租约: %v", err)
		}
		if err := app.ApplyProjectApplicationOverrides(map[string]interface{}{"app_name": "drain"}); !errors.Is(err, ErrApplicationClosed) {
			t.Errorf("准入封闭后仍可覆盖启动配置: %v", err)
		}
		task.Release()
		if err := <-closeDone; err != nil {
			t.Fatalf("启动入口等待自身请求排空导致关闭失败: %v", err)
		}
	})
}

// TestClosedApplicationRetainsShutdownResult 验证重复关闭立即返回首次释放结果，不再等待子应用转换。
func TestClosedApplicationRetainsShutdownResult(t *testing.T) {
	child := &App{}
	root := &App{applicationCatalog: &applicationCatalog{
		built: true, names: []string{"child"}, applications: map[string]*App{"child": child},
	}}
	shutdownErr := errors.New("资源关闭失败")
	var order []string
	if err := root.RegisterProvider(&shutdownTrackingProvider{name: "root", order: &order, err: shutdownErr}); err != nil {
		t.Fatal(err)
	}
	firstErr := awaitDrainTestOperation(t, "首次关闭", runDrainTestOperation(root.Close))
	if !errors.Is(firstErr, shutdownErr) {
		t.Fatalf("关闭未保留资源错误: %v", firstErr)
	}
	child.lifecycle.transitionLock.Lock()
	unlock := sync.OnceFunc(child.lifecycle.transitionLock.Unlock)
	defer unlock()
	retry := runDrainTestOperation(root.Close)
	select {
	case err := <-retry:
		if err != firstErr || len(order) != 1 {
			t.Errorf("关闭结果受后续子转换影响: 首次=%v 再次=%v 释放顺序=%v", firstErr, err, order)
		}
	case <-time.After(drainTestWaitLimit):
		unlock()
		_ = awaitDrainTestOperation(t, "解除子转换锁后的重复关闭", retry)
		t.Fatal("重复关闭等待了子应用转换锁")
	}
}

// TestApplicationDrainingProtectsOwnedStartup 验证子应用的在途启动回调仍可使用根依赖。
func TestApplicationDrainingProtectsOwnedStartup(t *testing.T) {
	for _, phase := range []string{"initialize", "boot", "lease"} {
		t.Run(phase, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			child := &App{container: NewContainer()}
			root := &App{container: NewContainer()}
			const key = "shared"
			shared := new(int)
			if err := root.Instance(key, shared); err != nil {
				t.Fatal(err)
			}
			var callbackErr error
			callback := func() {
				close(started)
				<-release
				if err := child.Instance("assembly", shared); err != nil {
					callbackErr = fmt.Errorf("已有启动回调不能完成装配: %w", err)
					return
				}
				if phase == "initialize" {
					if err := child.RegisterRouteLoader(func(*App) error { return nil }); err != nil {
						callbackErr = fmt.Errorf("既有初始化回调不能登记路由: %w", err)
						return
					}
					if err := child.RegisterProvider(&callbackProvider{}); err != nil {
						callbackErr = fmt.Errorf("既有初始化回调不能登记 Provider: %w", err)
						return
					}
				}
				if got, err := root.ResolveService(key); err != nil || got != shared {
					callbackErr = fmt.Errorf("子应用启动回调失去根应用依赖: 实例=%v 错误=%v", got, err)
				}
			}
			start := child.BootProviders
			if phase == "initialize" {
				base := t.TempDir()
				writeTestAppConfigFiles(t, base)
				child = NewConsoleAppUninitialized(base)
				if err := child.RegisterApplicationLoader(func(*App) error { callback(); return nil }); err != nil {
					t.Fatal(err)
				}
				start = child.Initialize
			} else {
				if err := child.RegisterProvider(&callbackProvider{boot: callback}); err != nil {
					t.Fatal(err)
				}
				if phase == "lease" {
					start = func() error {
						lease, err := child.AcquireRunLease()
						lease.Release()
						return err
					}
				}
			}
			root.applicationCatalog = &applicationCatalog{
				built: true, names: []string{"child"}, applications: map[string]*App{"child": child},
			}
			startDone := runDrainTestOperation(start)
			select {
			case <-started:
			case err := <-startDone:
				t.Fatalf("未进入启动回调: %v", err)
			case <-time.After(drainTestWaitLimit):
				unblock()
				_ = awaitDrainTestOperation(t, "解除回调门禁后的子启动", startDone)
				t.Fatal("子应用未按时进入启动回调")
			}
			closeDone := runDrainTestOperation(root.Close)
			select {
			case err := <-closeDone:
				if !errors.Is(err, ErrApplicationRunning) {
					t.Errorf("子应用正在启动时应允许重试: %v", err)
				}
			case <-time.After(drainTestWaitLimit):
				unblock()
				_ = awaitDrainTestOperation(t, "解除回调门禁后的子启动", startDone)
				_ = awaitDrainTestOperation(t, "子启动结束后的首次关闭", closeDone)
				t.Fatal("根应用在子应用启动回调中阻塞")
			}
			if root.State() != ApplicationStateDraining || child.State() != ApplicationStateDraining {
				t.Errorf("启动回调完成前已开始释放资源: 根=%s 子=%s", root.State(), child.State())
			}
			unblock()
			err := awaitDrainTestOperation(t, "子应用启动收尾", startDone)
			if callbackErr != nil {
				t.Error(callbackErr)
			}
			if phase == "lease" {
				if !errors.Is(err, ErrApplicationClosed) {
					t.Errorf("排空后在途启动仍可取得新租约: %v", err)
				}
			} else if err != nil {
				t.Errorf("在途启动阶段未能完成: %v", err)
			}
			if child.State() != ApplicationStateDraining {
				t.Errorf("启动尾声覆盖了已封闭的状态: %s", child.State())
			}
			if err := awaitDrainTestOperation(t, "根应用重试关闭", runDrainTestOperation(root.Close)); err != nil || child.State() != ApplicationStateClosed {
				t.Fatalf("子应用启动回调完成后重试失败: 子=%s 错误=%v", child.State(), err)
			}
		})
	}
}
