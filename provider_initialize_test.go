package framework

import (
	"errors"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// initializationStageProvider 用于验证 Provider 初始化阶段的顺序和幂等性。
type initializationStageProvider struct {
	name            string
	order           *[]string
	initializeCount int
	initializeErr   error
	panicInitialize bool
}

func (p *initializationStageProvider) Register(app *App) error {
	*p.order = append(*p.order, "register:"+p.name)
	return nil
}

func (p *initializationStageProvider) Initialize(_ *ServiceRegistration) error {
	p.initializeCount++
	*p.order = append(*p.order, "initialize:"+p.name)
	if p.panicInitialize {
		panic("initialize panic")
	}
	return p.initializeErr
}

func (p *initializationStageProvider) Boot(app *App) error {
	*p.order = append(*p.order, "boot:"+p.name)
	return nil
}

// TestInitializeProvidersRunsOptionalInitializersOnce 验证初始化阶段按注册顺序且只执行一次。
func TestInitializeProvidersRunsOptionalInitializersOnce(t *testing.T) {
	app := &App{
		container: NewContainer(),
	}
	order := make([]string, 0, 6)
	first := &initializationStageProvider{name: "first", order: &order}
	second := &initializationStageProvider{name: "second", order: &order}

	if err := app.RegisterProvider(first); err != nil {
		t.Fatalf("注册第一个 Provider 失败: %v", err)
	}
	if err := app.RegisterProvider(second); err != nil {
		t.Fatalf("注册第二个 Provider 失败: %v", err)
	}
	if err := app.initializeProviders(); err != nil {
		t.Fatalf("初始化 Provider 失败: %v", err)
	}
	if err := app.initializeProviders(); err != nil {
		t.Fatalf("重复初始化 Provider 失败: %v", err)
	}

	expected := []string{
		"register:first",
		"register:second",
		"initialize:first",
		"initialize:second",
	}
	if len(order) != len(expected) {
		t.Fatalf("Provider 执行次数不正确，期望 %d，实际 %d: %v", len(expected), len(order), order)
	}
	for index, value := range expected {
		if order[index] != value {
			t.Fatalf("Provider 执行顺序[%d]不正确，期望 %s，实际 %s", index, value, order[index])
		}
	}
	if first.initializeCount != 1 || second.initializeCount != 1 {
		t.Fatalf("Provider 初始化应各执行一次，实际 first=%d second=%d", first.initializeCount, second.initializeCount)
	}
}

// TestCacheProviderInitializesDuringApplicationInitialization 验证缓存由内置 Provider 完成初始化。
func TestCacheProviderInitializesDuringApplicationInitialization(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)

	app := NewAppUninitialized(basePath)
	if err := app.Initialize(); err != nil {
		t.Fatalf("初始化应用失败: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })

	if app.cache == nil {
		t.Fatal("应用初始化完成后缓存实例不应为空")
	}
	if app.Get("cache") != app.cache {
		t.Fatal("容器中的 cache 实例应与应用内部缓存快照保持一致")
	}
	if app.Get("log") != app.log {
		t.Fatal("容器中的 log 实例应与应用内部日志快照保持一致")
	}
	if app.Get("lang") != app.lang {
		t.Fatal("容器中的 lang 实例应与应用内部语言快照保持一致")
	}
}

// TestCookieAndSessionProvidersAssembleAfterConfigurationLoad 验证 Cookie 和 Session 不依赖后续内联初始化。
func TestCookieAndSessionProvidersAssembleAfterConfigurationLoad(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)

	app := NewAppUninitialized(basePath)
	if err := app.config.LoadAll(app.BasePath + "/config"); err != nil {
		t.Fatalf("加载测试配置失败: %v", err)
	}
	app.applyApplicationRuntimeConfig()
	if err := app.initializeProviders(); err != nil {
		t.Fatalf("初始化配置型 Provider 失败: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })

	if app.cookie == nil || app.session == nil {
		t.Fatalf("Provider 阶段应完成 Cookie 和 Session 装配: cookie=%v session=%v", app.cookie, app.session)
	}
	if app.Get("cookie") != app.cookie {
		t.Fatal("容器中的 cookie 实例应与应用内部 Cookie 快照保持一致")
	}
	if app.Get("session") != app.session {
		t.Fatal("容器中的 session 实例应与应用内部 Session 快照保持一致")
	}
}

// TestDatabaseProviderAssemblesAfterConfigurationLoad 验证数据库管理器和默认连接属于配置型 Provider 阶段。
func TestDatabaseProviderAssemblesAfterConfigurationLoad(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	setDatabaseStartupPolicyForTest(t, basePath, DatabaseStartupRequired)

	app := NewAppUninitialized(basePath)
	if err := app.config.LoadAll(app.BasePath + "/config"); err != nil {
		t.Fatalf("加载测试配置失败: %v", err)
	}
	app.applyApplicationRuntimeConfig()
	if err := app.initializeProviders(); err != nil {
		t.Fatalf("初始化配置型 Provider 失败: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })

	if app.dbManager == nil || app.db == nil {
		t.Fatalf("Provider 阶段应完成数据库装配: manager=%v db=%v", app.dbManager, app.db)
	}
	if app.Get("db_manager") != app.dbManager {
		t.Fatal("容器中的 db_manager 实例应与应用内部数据库管理器快照保持一致")
	}
	if app.Get("db") != app.db {
		t.Fatal("容器中的 db 实例应与应用内部数据库快照保持一致")
	}
	if app.view == nil {
		t.Fatal("Provider 阶段应完成 View 装配")
	}
	if app.Get("view") != app.view {
		t.Fatal("容器中的 view 实例应与应用内部视图快照保持一致")
	}
}

// TestInitializeProvidersAggregatesErrorsAndProtectsAgainstPanic 验证初始化失败会聚合且 panic 不会穿透应用边界。
func TestInitializeProvidersAggregatesErrorsAndProtectsAgainstPanic(t *testing.T) {
	app := &App{container: NewContainer()}
	firstErr := errors.New("first initialize failed")
	order := make([]string, 0, 3)
	first := &initializationStageProvider{name: "first", order: &order, initializeErr: firstErr}
	second := &initializationStageProvider{name: "second", order: &order, panicInitialize: true}
	third := &initializationStageProvider{name: "third", order: &order}

	for _, provider := range []*initializationStageProvider{first, second, third} {
		if err := app.RegisterProvider(provider); err != nil {
			t.Fatalf("注册 Provider 失败: %v", err)
		}
	}
	firstResult := app.initializeProviders()
	secondResult := app.initializeProviders()
	if !errors.Is(firstResult, firstErr) || !errors.Is(firstResult, ErrProviderCallbackPanic) {
		t.Fatalf("初始化错误应同时包含业务错误和 panic 错误，实际为 %v", firstResult)
	}
	if !errors.Is(secondResult, firstErr) || !errors.Is(secondResult, ErrProviderCallbackPanic) {
		t.Fatalf("重复初始化应返回稳定错误，实际为 %v", secondResult)
	}
	if third.initializeCount != 1 {
		t.Fatalf("前置 Provider 失败不应阻止后续初始化，实际 third=%d", third.initializeCount)
	}
}

// TestProviderRegisteredAfterInitializationRunsInitializer 验证应用初始化后再注册 Provider 时会立即完成初始化。
func TestProviderRegisteredAfterInitializationRunsInitializer(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)

	app := NewAppUninitialized(basePath)
	if err := app.Initialize(); err != nil {
		t.Fatalf("初始化应用失败: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })

	order := make([]string, 0, 3)
	provider := &initializationStageProvider{name: "late", order: &order}
	if err := app.RegisterProvider(provider); err != nil {
		t.Fatalf("初始化完成后注册 Provider 失败: %v", err)
	}
	if provider.initializeCount != 1 {
		t.Fatalf("初始化完成后注册的 Provider 应立即初始化，实际 %d 次", provider.initializeCount)
	}
	if err := app.BootProviders(); err != nil {
		t.Fatalf("启动延迟注册的 Provider 失败: %v", err)
	}
	expected := []string{"register:late", "initialize:late", "boot:late"}
	if len(order) != len(expected) {
		t.Fatalf("延迟注册 Provider 执行次数不正确，期望 %d，实际 %d: %v", len(expected), len(order), order)
	}
	for index, value := range expected {
		if order[index] != value {
			t.Fatalf("延迟注册 Provider 执行顺序[%d]不正确，期望 %s，实际 %s", index, value, order[index])
		}
	}
}

type blockedInitializeProvider struct {
	initializeStarted chan struct{}
	allowInitialize   chan struct{}
	initializeCount   atomic.Int32
	bootBeforeInit    atomic.Bool
}

func (p *blockedInitializeProvider) Register(*App) error { return nil }

func (p *blockedInitializeProvider) Initialize(*ServiceRegistration) error {
	p.initializeCount.Add(1)
	close(p.initializeStarted)
	<-p.allowInitialize
	return nil
}

func (p *blockedInitializeProvider) Boot(*App) error {
	if p.initializeCount.Load() == 0 {
		p.bootBeforeInit.Store(true)
	}
	return nil
}

type shutdownDuringRegistrationProvider struct {
	registerStarted     chan struct{}
	allowRegisterFinish chan struct{}
	initializeStarted   chan struct{}
	allowInitialize     chan struct{}
	initializeCount     atomic.Int32
	shutdownCount       atomic.Int32
	shutdownBeforeInit  atomic.Bool
}

func (p *shutdownDuringRegistrationProvider) Register(*App) error {
	close(p.registerStarted)
	<-p.allowRegisterFinish
	return nil
}

func (p *shutdownDuringRegistrationProvider) Initialize(*ServiceRegistration) error {
	p.initializeCount.Add(1)
	close(p.initializeStarted)
	<-p.allowInitialize
	return nil
}

func (p *shutdownDuringRegistrationProvider) Boot(*App) error { return nil }

func (p *shutdownDuringRegistrationProvider) Shutdown(*App) error {
	if p.initializeCount.Load() == 0 {
		p.shutdownBeforeInit.Store(true)
	}
	p.shutdownCount.Add(1)
	return nil
}

// TestProviderShutdownInitializesAdmittedProvider 验证关闭开始后已进入 Register 的 Provider
// 仍会先完成 Initialize，再按生命周期顺序执行 Shutdown。
func TestProviderShutdownInitializesAdmittedProvider(t *testing.T) {
	app := &App{container: NewContainer()}
	order := make([]string, 0, 1)
	if err := app.RegisterProvider(&initializationStageProvider{name: "initial", order: &order}); err != nil {
		t.Fatalf("注册初始 Provider 失败: %v", err)
	}
	if err := app.initializeProviders(); err != nil {
		t.Fatalf("初始化初始 Provider 失败: %v", err)
	}

	provider := &shutdownDuringRegistrationProvider{
		registerStarted:     make(chan struct{}),
		allowRegisterFinish: make(chan struct{}),
		initializeStarted:   make(chan struct{}),
		allowInitialize:     make(chan struct{}),
	}
	registerDone := make(chan error, 1)
	go func() { registerDone <- app.RegisterProvider(provider) }()
	select {
	case <-provider.registerStarted:
	case <-time.After(time.Second):
		t.Fatal("Provider Register 未按预期开始")
	}

	shutdownDone := make(chan error, 1)
	go func() {
		var err error
		app.shutdownProviders(&err)
		shutdownDone <- err
	}()
	deadline := time.Now().Add(time.Second)
	for {
		app.providers.lock.Lock()
		closing := app.providers.closing
		app.providers.lock.Unlock()
		if closing {
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatal("关闭阶段未及时阻止新的 Provider 注册")
		}
		time.Sleep(time.Millisecond)
	}
	close(provider.allowRegisterFinish)
	if err := <-registerDone; err != nil {
		t.Fatalf("已进入 Register 的 Provider 不应被拒绝: %v", err)
	}
	select {
	case <-provider.initializeStarted:
	case <-time.After(time.Second):
		t.Fatal("关闭阶段未先执行 Provider Initialize")
	}
	select {
	case err := <-shutdownDone:
		t.Fatalf("Initialize 未完成时 Shutdown 不应返回: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(provider.allowInitialize)
	if err := <-shutdownDone; err != nil {
		t.Fatalf("关闭 Provider 失败: %v", err)
	}
	if provider.initializeCount.Load() != 1 || provider.shutdownCount.Load() != 1 {
		t.Fatalf("Provider 生命周期次数错误: initialize=%d shutdown=%d", provider.initializeCount.Load(), provider.shutdownCount.Load())
	}
	if provider.shutdownBeforeInit.Load() {
		t.Fatal("Provider 不得在 Initialize 前执行 Shutdown")
	}
}

// TestProviderBootWaitsForInitialize 验证 Boot 和 Shutdown 都不会越过正在执行的 Initialize。
func TestProviderBootWaitsForInitialize(t *testing.T) {
	app := &App{container: NewContainer()}
	provider := &blockedInitializeProvider{
		initializeStarted: make(chan struct{}),
		allowInitialize:   make(chan struct{}),
	}
	if err := app.RegisterProvider(provider); err != nil {
		t.Fatalf("注册 Provider 失败: %v", err)
	}
	initializeDone := make(chan error, 1)
	go func() { initializeDone <- app.initializeProviders() }()
	select {
	case <-provider.initializeStarted:
	case <-time.After(time.Second):
		t.Fatal("Initialize 未按预期开始")
	}
	bootDone := make(chan error, 1)
	go func() { bootDone <- app.BootProviders() }()
	select {
	case err := <-bootDone:
		t.Fatalf("Initialize 未完成时 Boot 不应返回: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(provider.allowInitialize)
	if err := <-initializeDone; err != nil {
		t.Fatalf("Initialize 失败: %v", err)
	}
	if err := <-bootDone; err != nil {
		t.Fatalf("Boot 失败: %v", err)
	}
	if provider.bootBeforeInit.Load() {
		t.Fatal("Boot 不得早于 Initialize")
	}
	if provider.initializeCount.Load() != 1 {
		t.Fatalf("Initialize 应只执行一次，实际 %d 次", provider.initializeCount.Load())
	}
}

type exitingStageProvider struct {
	stage    string
	started  int
	booted   int
	shutDown int
	closeErr error
}

func (provider *exitingStageProvider) Register(*App) error {
	if provider.stage == "Register" {
		runtime.Goexit()
	}
	return nil
}

func (provider *exitingStageProvider) Initialize(*ServiceRegistration) error {
	provider.started++
	if provider.stage == "Initialize" {
		runtime.Goexit()
	}
	return nil
}

func (provider *exitingStageProvider) Boot(*App) error {
	provider.booted++
	if provider.stage == "Boot" {
		runtime.Goexit()
	}
	return nil
}

func (provider *exitingStageProvider) Shutdown(*App) error {
	provider.shutDown++
	if provider.stage == "Shutdown" {
		runtime.Goexit()
	}
	return provider.closeErr
}

// 退出观察必须来自调用协程自己的 defer，不能把普通的错误返回误认为 Goexit。
func awaitProviderExit(t *testing.T, call func() error) {
	t.Helper()
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		if err := call(); err != nil {
			t.Errorf("回调意外返回错误: %v", err)
		} else {
			t.Error("回调意外正常返回")
		}
	}()
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("Provider 回调未能结束")
	}
}

func TestProviderCallbackExitSettlesLifecycle(t *testing.T) {
	for _, stage := range []string{"Register", "Initialize", "Boot", "Shutdown"} {
		t.Run(stage, func(t *testing.T) {
			app := &App{container: NewContainer()}
			if stage == "Initialize" {
				path := t.TempDir()
				writeTestAppConfigFiles(t, path)
				app = NewAppUninitialized(path)
			}
			healthy := &exitingStageProvider{}
			if err := app.RegisterProvider(healthy); err != nil {
				t.Fatal(err)
			}
			provider := &exitingStageProvider{stage: stage}
			if stage == "Register" {
				awaitProviderExit(t, func() error { return app.RegisterProvider(provider) })
				if app.providers.registering != 0 || !errors.Is(app.StartupError(), ErrProviderCallbackAborted) {
					t.Fatal("退出的注册必须撤销登记、发布错误并允许关闭")
				}
			} else if err := app.RegisterProvider(provider); err != nil {
				t.Fatal(err)
			}
			switch stage {
			case "Initialize":
				trailing := &exitingStageProvider{}
				if err := app.RegisterProvider(trailing); err != nil {
					t.Fatal(err)
				}
				awaitProviderExit(t, app.Initialize)
				if app.State() != ApplicationStateFailed || !errors.Is(app.Initialize(), ErrProviderCallbackAborted) || app.BootProviders() == nil {
					t.Fatalf("退出的装配不得发布成功，状态为 %v", app.State())
				}
				if provider.started != 1 || trailing.booted != 0 {
					t.Fatal("已经退出的装配不得重试或继续启动")
				}
			case "Boot":
				awaitProviderExit(t, app.BootProviders)
				if app.providers.booting || app.State() != ApplicationStateFailed || !errors.Is(app.BootProviders(), ErrProviderCallbackAborted) {
					t.Fatalf("退出的启动必须结算，状态为 %v", app.State())
				}
			case "Shutdown":
				failure := errors.New("其他提供者关闭失败")
				healthy.closeErr = failure
				awaitProviderExit(t, app.Close)
				if app.State() != ApplicationStateClosed || !errors.Is(app.Close(), failure) || !errors.Is(app.Close(), ErrProviderCallbackAborted) {
					t.Fatalf("关闭终态丢失，状态 %v，错误 %v", app.State(), app.lifecycle.closeErr)
				}
			}
			if stage != "Shutdown" {
				_ = app.Close()
			}
			if healthy.shutDown != 1 || stage != "Register" && provider.shutDown != 1 {
				t.Fatalf("成功注册的提供者应恰好关闭一次，正常 %d，退出 %d", healthy.shutDown, provider.shutDown)
			}
		})
	}
}

func TestLateProviderInitializationExit(t *testing.T) {
	app := &App{container: NewContainer()}
	if err := app.initializeProviders(); err != nil {
		t.Fatal(err)
	}
	provider := &exitingStageProvider{stage: "Initialize"}
	awaitProviderExit(t, func() error { return app.RegisterProvider(provider) })
	if !errors.Is(app.StartupError(), ErrProviderCallbackAborted) || !errors.Is(app.BootProviders(), ErrProviderCallbackAborted) {
		t.Fatalf("迟到的初始化退出后启动应保留故障：%v", app.StartupError())
	}
	_ = app.Close()
	if provider.started != 1 || provider.booted != 0 || provider.shutDown != 1 {
		t.Fatalf("迟到的提供者阶段不一致：%+v", provider)
	}
}

type formattingProviderError struct{ inspect func() }

func (failure *formattingProviderError) Error() string {
	failure.inspect()
	return "提供者返回的错误"
}

type failedStageProvider struct {
	mockProvider
	registerErr   error
	initializeErr error
}

func (provider *failedStageProvider) Register(*App) error { return provider.registerErr }
func (provider *failedStageProvider) Initialize(*ServiceRegistration) error {
	return provider.initializeErr
}

// 外部错误可以在展示文本时读取注册状态；持有阶段锁时也不能调用它。
func TestProviderErrorFormattingAllowsRegistryAccess(t *testing.T) {
	for _, stage := range []string{"Register", "LateInitialize"} {
		t.Run(stage, func(t *testing.T) {
			app := &App{container: NewContainer()}
			failure := &formattingProviderError{inspect: func() {
				if !app.providers.lock.TryLock() {
					t.Error("持有注册锁时调用了外部错误")
					return
				}
				app.providers.lock.Unlock()
				if !app.providers.phaseMu.TryLock() {
					t.Error("持有阶段锁时调用了外部错误")
					return
				}
				app.providers.phaseMu.Unlock()
				_ = app.RegisterProvider(&mockProvider{})
			}}
			provider := &failedStageProvider{}
			if stage == "LateInitialize" {
				if err := app.initializeProviders(); err != nil {
					t.Fatal(err)
				}
				provider.initializeErr = failure
			} else {
				provider.registerErr = failure
			}
			err := app.RegisterProvider(provider)
			if !errors.Is(err, failure) || !errors.Is(app.StartupError(), failure) {
				t.Fatal("调用方和应用应能追溯原始错误")
			}
			if text := err.Error(); !strings.Contains(text, "提供者返回的错误") {
				t.Fatalf("呈现错误时丢失外部诊断: %s", text)
			}
		})
	}
}

// 首个关停的子应用退出时，后续兄弟和根应用都应结算，保留各自的错误身份。
func TestChildApplicationShutdownExitDrainsSiblings(t *testing.T) {
	root, first, last := &App{}, &App{}, &App{}
	root.applicationCatalog = &applicationCatalog{
		names:        []string{"first", "last", "root"},
		applications: map[string]*App{"first": first, "last": last, "root": root},
	}
	siblingErr := errors.New("兄弟关闭失败")
	for app, provider := range map[*App]*exitingStageProvider{
		first: {closeErr: siblingErr}, last: {stage: "Shutdown"}, root: {},
	} {
		if err := app.RegisterProvider(provider); err != nil {
			t.Fatal(err)
		}
	}
	awaitProviderExit(t, root.Close)
	if first.State() != ApplicationStateClosed || last.State() != ApplicationStateClosed || root.State() != ApplicationStateClosed {
		t.Fatalf("子应用退出后应完成所有应用，兄弟=%s，退出者=%s，根=%s", first.State(), last.State(), root.State())
	}
	if err := root.Close(); !errors.Is(err, siblingErr) || !errors.Is(err, ErrProviderCallbackAborted) {
		t.Fatalf("根应用遗漏了下级的关停错误: %v", err)
	}
}

// 超过诊断上限时，省略提示也要允许外部错误读取或更新应用诊断。
func TestOmittedStartupErrorsAllowReentrantFormatting(t *testing.T) {
	app := &App{}
	failure := &formattingProviderError{inspect: func() {
		if !app.startupMu.TryLock() {
			t.Error("输出省略提示时持有应用诊断锁")
			return
		}
		app.startupMu.Unlock()
	}}
	app.recordStartupError(failure)
	for range maxStartupErrors {
		app.recordStartupError(errors.New("其他启动错误"))
	}
	err := app.StartupError()
	if !errors.Is(err, failure) || !strings.Contains(err.Error(), "另有省略 1 条启动错误") {
		t.Fatal("启动诊断丢失原始错误或省略计数")
	}
}
