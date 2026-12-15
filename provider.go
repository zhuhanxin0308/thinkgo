package framework

import (
	"errors"
	"fmt"
	"reflect"
	"sync"

	"github.com/zhuhanxin0308/thinkgo/v3/event"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/cleanup"
)

var (
	// ErrInvalidProvider 表示 Provider 为空或不是非空指针。
	ErrInvalidProvider = errors.New("无效服务提供者")
	// ErrDuplicateProvider 表示同一 Provider 实例已注册。
	ErrDuplicateProvider = errors.New("服务提供者重复注册")
	// ErrProviderRegistrationClosed 表示应用已开始启动或关闭，不再接受新 Provider。
	ErrProviderRegistrationClosed = errors.New("服务提供者注册阶段已关闭")
	// ErrProviderLifecycleClosed 表示 Provider 生命周期已经关闭。
	ErrProviderLifecycleClosed = errors.New("服务提供者生命周期已关闭")
	// ErrProviderCallbackPanic 表示 Provider 回调 panic 已转换为错误。
	ErrProviderCallbackPanic = errors.New("服务提供者回调发生 panic")
	// ErrProviderCallbackAborted 表示提供者在返回阶段结果前退出了调用协程。
	ErrProviderCallbackAborted = errors.New("服务提供者回调在返回前退出")
)

// ServiceProvider 定义可失败的注册与启动阶段。
type ServiceProvider interface {
	// Register 只绑定服务和注册监听器，不执行依赖其它 Provider 的启动逻辑。
	Register(app *App) error
	// Boot 在全部成功 Register 后按注册顺序执行。
	Boot(app *App) error
}

// ServiceProviderInitializer 是可选的配置完成后初始化阶段。
//
// 该接口保持为可选接口，以兼容只有 Register 和 Boot 的现有 Provider。
// Initialize 执行时，应用配置和环境覆盖已经完成，但应用尚未进入 Boot 阶段。
type ServiceProviderInitializer interface {
	Initialize(app *App) error
}

// ServiceProviderRegistrationInitializer 支持在初始化中同步装配条件依赖，
// 迟到注册的原生 Provider 必须用此接口替代旧 Initialize(*App)。
// 通过会话写入的业务绑定在该回调成功后共同提交。
type ServiceProviderRegistrationInitializer interface {
	Initialize(*ServiceRegistration) error
}

func hasProviderInitializer(p ServiceProvider) bool {
	_, old := p.(ServiceProviderInitializer)
	_, scoped := p.(ServiceProviderRegistrationInitializer)
	return old || scoped
}

// ServiceProviderShutdown 是可选的资源释放阶段，按注册逆序执行。
type ServiceProviderShutdown interface {
	Shutdown(app *App) error
}

type providerIdentity struct {
	typeName string
	pointer  uintptr
}

type providerRegistration struct {
	provider     ServiceProvider
	registered   bool
	initialized  bool
	initializing bool
}

type providerLifecycle struct {
	lock               sync.Mutex
	phaseMu            sync.Mutex
	condition          *sync.Cond
	providers          []*providerRegistration
	identities         map[providerIdentity]struct{}
	registering        int
	applicationPhases  int
	closing            bool
	registrationClosed bool
	booting            bool
	booted             bool
	closed             bool
	bootErr            error
	initializeOnce     sync.Once
	initializeErr      error
	initializing       bool
	initialized        bool
}

// RegisterProvider 完成单个 Provider 的 Register；错误会进入应用启动错误。
func (app *App) RegisterProvider(provider ServiceProvider) error {
	if app == nil {
		return ErrNilApplication
	}
	identity, err := identifyProvider(provider)
	if err != nil {
		app.recordStartupError(err)
		return err
	}
	lifecycle := &app.providers
	lifecycle.lock.Lock()
	lifecycle.initializeLocked()
	if app.providerRegistrationClosedLocked() {
		lifecycle.lock.Unlock()
		return ErrProviderRegistrationClosed
	}
	if _, legacy := provider.(ServiceProviderInitializer); legacy && lifecycle.initialized {
		lifecycle.lock.Unlock()
		return fmt.Errorf("%w: %T.Initialize(*App) 只支持初始装配", ErrServiceRegistrationSessionRequired, provider)
	}
	if _, exists := lifecycle.identities[identity]; exists {
		lifecycle.lock.Unlock()
		return ErrDuplicateProvider
	}
	lifecycle.identities[identity] = struct{}{}
	registration := &providerRegistration{provider: provider}
	lifecycle.providers = append(lifecycle.providers, registration)
	lifecycle.registering++
	lifecycle.lock.Unlock()

	registerErr := settleProviderPhase(func() error {
		return safeProviderRegister(provider, app)
	}, func(err error) error {
		lifecycle.lock.Lock()
		defer lifecycle.lock.Unlock()
		defer lifecycle.condition.Broadcast()
		lifecycle.registering--
		if err != nil {
			delete(lifecycle.identities, identity)
			lifecycle.removeRegistrationLocked(registration)
			wrapped := &lifecycleStageError{fmt.Sprintf("服务提供者 %T 注册失败", provider), err}
			app.recordStartupError(wrapped)
			return wrapped
		}
		registration.registered = true
		registration.initialized = !hasProviderInitializer(provider)
		return nil
	})
	if registerErr != nil {
		return registerErr
	}
	if lifecycle.providerWasInitialized(provider) {
		return app.initializeLateProvider(registration)
	}
	return nil
}

// providerRegistrationClosedLocked 同时核对 Provider 和应用装配窗口，调用者持有 Provider 注册锁。
func (app *App) providerRegistrationClosedLocked() bool {
	lifecycle := &app.providers
	return lifecycle.registrationClosed || lifecycle.closing || lifecycle.closed || app.assemblyState().stopsAdmission()
}

// initializeProviders 执行可选的 Provider 初始化阶段，并缓存结果避免重复装配。
func (app *App) initializeProviders() error {
	if app == nil {
		return ErrNilApplication
	}
	lifecycle := &app.providers
	lifecycle.lock.Lock()
	if (lifecycle.registrationClosed || lifecycle.closing) && !lifecycle.initialized {
		lifecycle.lock.Unlock()
		return ErrProviderLifecycleClosed
	}
	lifecycle.lock.Unlock()
	lifecycle.initializeOnce.Do(func() {
		lifecycle.phaseMu.Lock()
		defer lifecycle.phaseMu.Unlock()
		lifecycle.lock.Lock()
		lifecycle.initializeLocked()
		if lifecycle.closing || lifecycle.closed {
			lifecycle.initializeErr = ErrProviderLifecycleClosed
			lifecycle.lock.Unlock()
			return
		}
		lifecycle.initializing = true
		lifecycle.lock.Unlock()

		_ = app.initializePendingProviders(true)
	})
	lifecycle.lock.Lock()
	defer lifecycle.lock.Unlock()
	return lifecycle.initializeErr
}

func (lifecycle *providerLifecycle) providerWasInitialized(provider ServiceProvider) bool {
	lifecycle.lock.Lock()
	defer lifecycle.lock.Unlock()
	for _, registration := range lifecycle.providers {
		if registration.provider == provider {
			return lifecycle.initialized && !lifecycle.registrationClosed && !lifecycle.closing && !lifecycle.closed
		}
	}
	return false
}

// initializePendingProviders 在阶段锁内串行完成所有已注册但尚未尝试初始化的 Provider。
func (app *App) initializePendingProviders(finishInitialPhase bool) error {
	lifecycle := &app.providers
	initializeErrors := make([]error, 0)
	var active *providerRegistration
	// 回调未返回时不能重试它的副作用，也不能把同批尚未开始的条目标为已尝试。
	defer func() {
		if active == nil {
			return
		}
		initializeErr := errors.Join(append(initializeErrors, &lifecycleStageError{fmt.Sprintf("服务提供者 %T 初始化失败", active.provider), ErrProviderCallbackAborted})...)
		lifecycle.lock.Lock()
		for _, registration := range lifecycle.providers {
			registration.initializing = false
		}
		active.initialized = true
		lifecycle.initializeErr = errors.Join(lifecycle.initializeErr, initializeErr)
		if finishInitialPhase {
			lifecycle.initialized = true
			lifecycle.initializing = false
		}
		lifecycle.condition.Broadcast()
		lifecycle.lock.Unlock()
		app.recordStartupError(initializeErr)
	}()
	for {
		lifecycle.lock.Lock()
		for lifecycle.registering > 0 {
			lifecycle.condition.Wait()
		}
		pending := make([]*providerRegistration, 0)
		for _, registration := range lifecycle.providers {
			if !registration.registered || registration.initialized || registration.initializing {
				continue
			}
			registration.initializing = true
			pending = append(pending, registration)
		}
		if len(pending) == 0 {
			initializeErr := errors.Join(initializeErrors...)
			if finishInitialPhase {
				// 检查完待处理 Provider 后，在同一锁内结束初始化阶段。
				lifecycle.initializeErr = initializeErr
				lifecycle.initializing = false
				lifecycle.initialized = true
				lifecycle.condition.Broadcast()
			}
			lifecycle.lock.Unlock()
			return initializeErr
		}
		lifecycle.lock.Unlock()
		for _, registration := range pending {
			active = registration
			var initializeErr error
			if hasProviderInitializer(registration.provider) {
				initializeErr = safeProviderInitialize(registration.provider, app)
			}
			lifecycle.lock.Lock()
			registration.initializing = false
			registration.initialized = true
			lifecycle.condition.Broadcast()
			lifecycle.lock.Unlock()
			active = nil
			if initializeErr != nil {
				initializeErrors = append(initializeErrors, &lifecycleStageError{fmt.Sprintf("服务提供者 %T 初始化失败", registration.provider), initializeErr})
			}
		}
	}
}

// initializeLateProvider 保证迟到 Provider 不会与 Boot 或 Shutdown 并发执行。
func (app *App) initializeLateProvider(registration *providerRegistration) error {
	if registration == nil {
		return nil
	}
	lifecycle := &app.providers
	lifecycle.phaseMu.Lock()
	defer lifecycle.phaseMu.Unlock()
	lifecycle.lock.Lock()
	if !lifecycle.initialized || lifecycle.registrationClosed || lifecycle.closing || lifecycle.closed || registration.initialized {
		lifecycle.lock.Unlock()
		return nil
	}
	registration.initializing = true
	lifecycle.lock.Unlock()

	return settleProviderPhase(func() error {
		if hasProviderInitializer(registration.provider) {
			return safeProviderInitialize(registration.provider, app)
		}
		return nil
	}, func(err error) error {
		lifecycle.lock.Lock()
		defer lifecycle.lock.Unlock()
		defer lifecycle.condition.Broadcast()
		registration.initializing = false
		registration.initialized = true
		if err != nil {
			err = &lifecycleStageError{fmt.Sprintf("服务提供者 %T 初始化失败", registration.provider), err}
			lifecycle.initializeErr = errors.Join(lifecycle.initializeErr, err)
			app.recordStartupError(err)
		}
		return err
	})
}

// BootProviders 确保框架构造器创建的应用先完成 Initialize，再关闭注册阶段并按确定顺序启动全部 Provider。
// 手工构造的零值 App 仍保留仅启动已注册 Provider 的底层契约；已经失败的初始化不允许绕过。
func (app *App) BootProviders() error {
	if err := app.lockStartupTransition(); err != nil {
		return err
	}
	defer app.lifecycle.transitionLock.Unlock()
	app.lifecycle.lock.Lock()
	state := app.lifecycle.currentStateLocked()
	requiresInitialization := app.lifecycle.requiresInitialization
	initialized := app.lifecycle.initialized
	app.lifecycle.lock.Unlock()
	if state.stopsAdmission() {
		return ErrApplicationClosed
	}
	if state == ApplicationStateFailed {
		return app.failedLifecycleError()
	}
	if state == ApplicationStateRunning {
		return nil
	}
	if (requiresInitialization && !initialized) || state == ApplicationStateInitializing {
		if err := app.initializeLocked(); err != nil {
			return err
		}
	}
	return app.bootProviders(requiresInitialization)
}

// bootProviders 只执行 Provider 启动阶段；调用方必须持有应用转换锁并完成初始化判定。
func (app *App) bootProviders(checkStartup bool) error {
	if checkStartup {
		if err := app.StartupError(); err != nil {
			app.lifecycle.lock.Lock()
			app.lifecycle.state = ApplicationStateFailed
			app.lifecycle.lock.Unlock()
			return err
		}
	}
	lifecycle := &app.providers
	lifecycle.lock.Lock()
	if lifecycle.closed || lifecycle.closing {
		lifecycle.lock.Unlock()
		return ErrProviderLifecycleClosed
	}
	initializeStarted := lifecycle.initializing || lifecycle.initialized
	lifecycle.lock.Unlock()
	if initializeStarted {
		if initializeErr := app.initializeProviders(); initializeErr != nil {
			app.recordStartupError(initializeErr)
			return initializeErr
		}
	}
	lifecycle.lock.Lock()
	lifecycle.initializeLocked()
	if lifecycle.closed || lifecycle.closing {
		lifecycle.lock.Unlock()
		return ErrProviderLifecycleClosed
	}
	if lifecycle.booted {
		err := lifecycle.bootErr
		lifecycle.lock.Unlock()
		return err
	}
	lifecycle.registrationClosed = true
	lifecycle.booting = true
	for lifecycle.registering > 0 || lifecycle.applicationPhases > 0 {
		lifecycle.condition.Wait()
	}
	lifecycle.lock.Unlock()

	lifecycle.phaseMu.Lock()
	defer lifecycle.phaseMu.Unlock()
	// 等待中的注册可能刚刚失败。先复查，再派发启动事件，避免把同一错误重复计入启动记录。
	var registrationErr error
	if checkStartup {
		registrationErr = app.StartupError()
	}
	return settleProviderPhase(func() error {
		if registrationErr != nil {
			return registrationErr
		}
		return app.runProviderBoot(initializeStarted)
	}, func(bootErr error) error {
		lifecycle.lock.Lock()
		lifecycle.booting = false
		lifecycle.booted = true
		lifecycle.bootErr = bootErr
		lifecycle.condition.Broadcast()
		lifecycle.lock.Unlock()
		app.lifecycle.lock.Lock()
		if bootErr != nil {
			app.lifecycle.state = ApplicationStateFailed
		} else if app.lifecycle.state == ApplicationStateBooting {
			app.lifecycle.state = ApplicationStateInitialized
		}
		app.lifecycle.lock.Unlock()
		if bootErr != nil && registrationErr == nil {
			app.recordStartupError(bootErr)
		}
		return bootErr
	})
}

// runProviderBoot 执行已经获准的单次启动，调用者负责向其他生命周期阶段发布终态。
func (app *App) runProviderBoot(initializeStarted bool) error {
	lifecycle := &app.providers
	lifecycle.lock.Lock()
	initializeErr := lifecycle.initializeErr
	if initializeStarted && initializeErr == nil {
		lifecycle.lock.Unlock()
		initializeErr = app.initializePendingProviders(false)
		lifecycle.lock.Lock()
	}
	providers := lifecycle.snapshotProvidersLocked()
	lifecycle.lock.Unlock()
	app.lifecycle.lock.Lock()
	if app.lifecycle.state != ApplicationStateRunning {
		app.lifecycle.state = ApplicationStateBooting
	}
	app.lifecycle.lock.Unlock()

	bootErr := initializeErr
	if bootErr == nil {
		bootErr = app.dispatchAppInit()
	}
	if bootErr == nil {
		for _, provider := range providers {
			if err := safeProviderBoot(provider, app); err != nil {
				bootErr = &lifecycleStageError{fmt.Sprintf("服务提供者 %T 启动失败", provider), err}
				break
			}
		}
	}
	return bootErr
}

func (lifecycle *providerLifecycle) initializeLocked() {
	if lifecycle.condition == nil {
		lifecycle.condition = sync.NewCond(&lifecycle.lock)
	}
	if lifecycle.identities == nil {
		lifecycle.identities = make(map[providerIdentity]struct{})
	}
}

func (lifecycle *providerLifecycle) snapshotProvidersLocked() []ServiceProvider {
	providers := make([]ServiceProvider, 0, len(lifecycle.providers))
	for _, registration := range lifecycle.providers {
		if registration.registered {
			providers = append(providers, registration.provider)
		}
	}
	return providers
}

func (lifecycle *providerLifecycle) removeRegistrationLocked(target *providerRegistration) {
	for index, registration := range lifecycle.providers {
		if registration != target {
			continue
		}
		copy(lifecycle.providers[index:], lifecycle.providers[index+1:])
		last := len(lifecycle.providers) - 1
		lifecycle.providers[last] = nil
		lifecycle.providers = lifecycle.providers[:last]
		return
	}
}

func (app *App) dispatchLifecycleEvent(currentEvent event.Event) error {
	if app.event == nil {
		return nil
	}
	if err := app.event.Dispatch(currentEvent); err != nil {
		return fmt.Errorf("分发生命周期事件 %q 失败: %w", currentEvent.Name(), err)
	}
	return nil
}

// dispatchAppInit 保证 AppInit 在 Initialize 中触发一次；直接使用底层
// BootProviders 的扩展场景仍会在启动服务前补发同一事件。
func (app *App) dispatchAppInit() error {
	if app == nil {
		return ErrNilApplication
	}
	app.appInitOnce.Do(func() {
		app.appInitErr = app.dispatchLifecycleEvent(event.NewAppInitEvent())
	})
	return app.appInitErr
}

func (app *App) shutdownProviders(result *error) {
	lifecycle := &app.providers
	lifecycle.lock.Lock()
	lifecycle.initializeLocked()
	// 先阻止新的 Register，再等待已经进入 Register 的 Provider 完成；这些 Provider
	// 仍然需要经过 Initialize，不能直接进入 Shutdown。
	lifecycle.closing = true
	lifecycle.condition.Broadcast()
	for lifecycle.registering > 0 || lifecycle.applicationPhases > 0 || lifecycle.booting {
		lifecycle.condition.Wait()
	}
	lifecycle.lock.Unlock()

	lifecycle.phaseMu.Lock()
	defer lifecycle.phaseMu.Unlock()
	lifecycle.lock.Lock()
	shouldInitializePending := lifecycle.initialized
	lifecycle.lock.Unlock()

	lifecycle.lock.Lock()
	lifecycle.registrationClosed = true
	providers := lifecycle.snapshotProvidersLocked()
	lifecycle.lock.Unlock()

	// 先登记所有关闭动作，逆序执行。较晚的提供者即便退出也不能跳过较早的依赖。
	for _, provider := range providers {
		if shutdown, ok := provider.(ServiceProviderShutdown); ok {
			defer settleProviderPhase(func() error { return safeProviderShutdown(shutdown, app) }, func(err error) error {
				if err != nil {
					*result = errors.Join(*result, &lifecycleStageError{fmt.Sprintf("服务提供者 %T 关闭失败", provider), err})
				}
				return err
			})
		}
	}
	defer func() {
		lifecycle.lock.Lock()
		lifecycle.closed = true
		lifecycle.lock.Unlock()
	}()
	if shouldInitializePending {
		cleanup.Run(result, "关闭前初始化提供者", func() error { return app.initializePendingProviders(false) })
	}
}

func identifyProvider(provider ServiceProvider) (providerIdentity, error) {
	if provider == nil {
		return providerIdentity{}, fmt.Errorf("%w: 服务提供者不能为空", ErrInvalidProvider)
	}
	value := reflect.ValueOf(provider)
	if value.Kind() != reflect.Pointer || value.IsNil() {
		return providerIdentity{}, fmt.Errorf("%w: 服务提供者必须是非空指针", ErrInvalidProvider)
	}
	return providerIdentity{typeName: value.Type().String(), pointer: value.Pointer()}, nil
}

func safeProviderRegister(provider ServiceProvider, app *App) (err error) {
	return catchProviderPanic("Register", func() error { return provider.Register(app) })
}

func safeProviderInitialize(provider ServiceProvider, app *App) (err error) {
	return catchProviderPanic("Initialize", func() error {
		if scoped, ok := provider.(ServiceProviderRegistrationInitializer); ok {
			var writes serviceBindingWrites
			if err := runServiceRegistration(app, true, &writes, scoped.Initialize); err != nil {
				return err
			}
			return writes.commit(app, func() {})
		}
		return provider.(ServiceProviderInitializer).Initialize(app)
	})
}

func safeProviderBoot(provider ServiceProvider, app *App) (err error) {
	return catchProviderPanic("Boot", func() error { return provider.Boot(app) })
}

func safeProviderShutdown(provider ServiceProviderShutdown, app *App) (err error) {
	return catchProviderPanic("Shutdown", func() error { return provider.Shutdown(app) })
}

// catchProviderPanic 区分旧模式下的空值 panic 与 Goexit，后者保留原协程退出语义。
func catchProviderPanic(stage string, callback func() error) error {
	return cleanup.Catch(callback, func(value any) error {
		return fmt.Errorf("%w: %s: %v", ErrProviderCallbackPanic, stage, value)
	})
}

// settleProviderPhase 始终在执行回调的原协程中结算。Goexit 展开 defer 时使用预留的失败结果。
func settleProviderPhase(callback func() error, settle func(error) error) (err error) {
	err = ErrProviderCallbackAborted
	defer func() { err = settle(err) }()
	return callback()
}

// 生命周期结算只保存外部错误，展示时才执行其 Error 或 Format，避免外部代码重入阶段锁。
type lifecycleStageError struct {
	stage string
	cause error
}

func (err *lifecycleStageError) Error() string { return fmt.Sprintf("%s: %v", err.stage, err.cause) }
func (err *lifecycleStageError) Unwrap() error { return err.cause }
