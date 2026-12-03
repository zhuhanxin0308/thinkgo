package framework

import (
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"
)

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
