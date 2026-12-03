package framework

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
)

// ErrApplicationServiceRegistrationInProgress 表示同类型服务仍在注册或替换。
var ErrApplicationServiceRegistrationInProgress = errors.New("应用服务正在注册")

// Service 是应用服务基类，对应 ThinkPHP 的 think\Service。
// 业务服务嵌入该类型后即可在无参数 Register、Boot 中取得当前 App。
type Service struct {
	application *App
}

// 锁只协调归属访问，登记记录由应用持有，从而保持 Service 的值复制语义。
var serviceBindingMu sync.RWMutex

type applicationServiceBinding struct {
	lastRegistered *App
	registrations  int
}

// App 返回当前服务所属应用。
func (service *Service) App() *App {
	if service == nil {
		return nil
	}
	serviceBindingMu.RLock()
	defer serviceBindingMu.RUnlock()
	return service.application
}

func (service *Service) applicationServiceBase() *Service {
	return service
}

// 同一基类也可以由同一应用的多个业务服务嵌入，每个在途或已发布的注册各占一份。
func (service *Service) claimApplication(app *App) error {
	serviceBindingMu.Lock()
	defer serviceBindingMu.Unlock()
	previous := service.application
	if previous != nil && previous != app {
		if previous.serviceBindings[service].registrations > 0 && previous.State() != ApplicationStateClosed {
			return fmt.Errorf("%w: 应用服务仍归属另一个应用", ErrInvalidProvider)
		}
		delete(previous.serviceBindings, service)
	}
	if app.serviceBindings == nil {
		app.serviceBindings = make(map[*Service]applicationServiceBinding)
	}
	binding := app.serviceBindings[service]
	if binding.registrations == 0 {
		binding.lastRegistered = previous
	}
	binding.registrations++
	app.serviceBindings[service] = binding
	service.application = app
	return nil
}

// 发布成功后保留归属；候选失败或旧服务退出最后一个回调时归还本次注册。
func (service *Service) settleRegistration(published bool) {
	serviceBindingMu.Lock()
	defer serviceBindingMu.Unlock()
	app := service.application
	binding := app.serviceBindings[service]
	if published {
		binding.lastRegistered = app
	} else {
		binding.registrations--
	}
	if binding.registrations == 0 {
		delete(app.serviceBindings, service)
		service.application = binding.lastRegistered
		return
	}
	app.serviceBindings[service] = binding
}

type sessionServiceRegister interface {
	Register(*ServiceRegistration) error
}
type sessionServiceRegisterWithoutError interface{ Register(*ServiceRegistration) }
type sessionServiceInitialize interface {
	Initialize(*ServiceRegistration) error
}
type sessionServiceInitializeWithoutError interface{ Initialize(*ServiceRegistration) }

func needsRegistrationMigration(service any, transactional bool) bool {
	_, sr := service.(sessionServiceRegister)
	_, sr0 := service.(sessionServiceRegisterWithoutError)
	_, si := service.(sessionServiceInitialize)
	_, si0 := service.(sessionServiceInitializeWithoutError)
	_, old := service.(serviceInitialize)
	_, old0 := service.(serviceInitializeWithoutError)
	// 不能混合根容器回调与会话初始化。失败候选的旧 Register 即使不返回错误也已污染根绑定。
	return (!sr && !sr0 && (transactional || si || si0)) || (transactional && (old || old0))
}

type serviceRegister interface {
	Register() error
}

type serviceRegisterWithoutError interface {
	Register()
}

type serviceInitialize interface {
	Initialize() error
}

type serviceInitializeWithoutError interface {
	Initialize()
}

type serviceBoot interface {
	Boot() error
}

type serviceBootWithoutError interface {
	Boot()
}

type serviceShutdown interface {
	Shutdown() error
}

type serviceShutdownWithoutError interface {
	Shutdown()
}

type applicationServiceProvider struct {
	service interface{}
	base    *Service
}

func (provider *applicationServiceProvider) resolveBase() error {
	bound, ok := provider.service.(interface{ applicationServiceBase() *Service })
	if !ok {
		return nil
	}
	// 多层嵌入的中间指针可能为空，取基类时应沿用 Register 的回调错误合同。
	return catchProviderPanic("Register", func() error {
		provider.base = bound.applicationServiceBase()
		return nil
	})
}

// Register 注册 ThinkPHP 风格应用服务。force 允许在 Boot 前替换同类型实例。
// 已进入初始化阶段的旧实例仍在候选实例初始化成功后才被替换。
// 首次初始化与替换争用生命周期阶段时，可在该阶段结束后重试替换。
// 嵌入 Service 的实例在原应用关闭或其替换关闭回调结束后才可注册到其他应用。
// 注册过程中由回调建立的资源由服务负责管理。
func (app *App) Register(service interface{}, force ...bool) error {
	if app == nil {
		return ErrNilApplication
	}
	if len(force) > 1 {
		return fmt.Errorf("Register 最多只能指定一个 force 参数")
	}
	if provider, ok := service.(ServiceProvider); ok {
		return app.RegisterProvider(provider)
	}
	return app.registerApplicationService(service, false, force...)
}

func (app *App) registerApplicationService(service any, phaseHeld bool, force ...bool) error {
	if len(force) > 1 {
		return fmt.Errorf("Register 最多只能指定一个 force 参数")
	}
	if err := validateApplicationService(service); err != nil {
		return err
	}
	forceRegister := len(force) == 1 && force[0]
	serviceType := reflect.TypeOf(service)
	app.applicationServiceMu.Lock()
	if _, inFlight := app.applicationServiceInFlight[serviceType]; inFlight {
		app.applicationServiceMu.Unlock()
		return fmt.Errorf("%w: %T", ErrApplicationServiceRegistrationInProgress, service)
	}
	previous := findApplicationService(app.applicationServices, service)
	if previous != nil && !forceRegister {
		app.applicationServiceMu.Unlock()
		return nil
	}
	if app.applicationServiceInFlight == nil {
		app.applicationServiceInFlight = make(map[reflect.Type]struct{})
	}
	app.applicationServiceInFlight[serviceType] = struct{}{}
	app.applicationServiceMu.Unlock()
	defer func() {
		app.applicationServiceMu.Lock()
		delete(app.applicationServiceInFlight, serviceType)
		app.applicationServiceMu.Unlock()
	}()
	return app.registerApplicationServiceProvider(&applicationServiceProvider{service: service}, previous, phaseHeld)
}

// GetService 返回首个同类型应用服务，对应 ThinkPHP App::getService。
// 参数可以是服务实例或类型名。短名 *包名.类型 按注册顺序匹配。
// *导入路径.类型 可定位指定包，*"导入路径".类型 可显式区分与短名相同的路径。
// 限定名仍有歧义时返回 nil，此时可以按实例类型查找。
func (app *App) GetService(service interface{}) interface{} {
	if app == nil || service == nil {
		return nil
	}
	app.applicationServiceMu.RLock()
	registered := findApplicationService(app.applicationServices, service)
	app.applicationServiceMu.RUnlock()
	if registered == nil {
		return nil
	}
	return registered.service
}

func findApplicationService(services []*applicationServiceProvider, target interface{}) *applicationServiceProvider {
	targetType := reflect.TypeOf(target)
	name, byName := target.(string)
	name = strings.TrimSpace(name)
	for _, current := range services {
		serviceType := reflect.TypeOf(current.service)
		if serviceType == targetType || byName && serviceType.String() == name {
			return current
		}
	}
	if !byName || !strings.HasPrefix(name, "*") {
		return nil
	}
	var match *applicationServiceProvider
	for _, current := range services {
		typ := reflect.TypeOf(current.service).Elem()
		path, typeName := typ.PkgPath(), typ.Name()
		if path == "" || typeName == "" {
			continue
		}
		if name != "*"+path+"."+typeName && name != `*"`+path+`".`+typeName {
			continue
		}
		if match != nil {
			return nil
		}
		match = current
	}
	return match
}

// BootService 单独执行一个 ThinkPHP 风格服务的 Boot 回调。
func (app *App) BootService(service interface{}) error {
	if app == nil {
		return ErrNilApplication
	}
	if err := validateApplicationService(service); err != nil {
		return err
	}
	return safeProviderBoot(&applicationServiceProvider{service: service}, app)
}

func validateApplicationService(service interface{}) error {
	if service == nil {
		return fmt.Errorf("%w: 应用服务不能为空", ErrInvalidProvider)
	}
	value := reflect.ValueOf(service)
	if value.Kind() != reflect.Pointer || value.IsNil() {
		return fmt.Errorf("%w: 应用服务必须是非空指针", ErrInvalidProvider)
	}
	if _, ok := service.(sessionServiceRegister); ok {
		return nil
	}
	if _, ok := service.(sessionServiceRegisterWithoutError); ok {
		return nil
	}
	if _, ok := service.(serviceRegister); ok {
		return nil
	}
	if _, ok := service.(serviceRegisterWithoutError); ok {
		return nil
	}
	return fmt.Errorf("%w: 应用服务 %T 必须实现 Register() 或 Register() error", ErrInvalidProvider, service)
}

func (provider *applicationServiceProvider) Register(app *App) error {
	// 此适配器只能由应用服务注册入口驱动，不能脱离候选写集独立调用 Register。
	return fmt.Errorf("%w: 使用 App.Register 注册业务服务", ErrInvalidProvider)
}

func (provider *applicationServiceProvider) registerCandidate(app *App, phaseHeld bool, writes *serviceBindingWrites) error {
	return catchProviderPanic("Register", func() error {
		switch service := provider.service.(type) {
		case sessionServiceRegister:
			return runServiceRegistration(app, phaseHeld, writes, service.Register)
		case sessionServiceRegisterWithoutError:
			return runServiceRegistration(app, phaseHeld, writes, func(s *ServiceRegistration) error { service.Register(s); return nil })
		case serviceRegister:
			return service.Register()
		default:
			provider.service.(serviceRegisterWithoutError).Register()
			return nil
		}
	})
}

func (provider *applicationServiceProvider) initializeCandidate(app *App, writes *serviceBindingWrites) error {
	return catchProviderPanic("Initialize", func() error {
		switch service := provider.service.(type) {
		case sessionServiceInitialize:
			return runServiceRegistration(app, true, writes, service.Initialize)
		case sessionServiceInitializeWithoutError:
			return runServiceRegistration(app, true, writes, func(s *ServiceRegistration) error { service.Initialize(s); return nil })
		case serviceInitialize:
			return service.Initialize()
		case serviceInitializeWithoutError:
			service.Initialize()
		}
		return nil
	})
}

// Initialize 用于已发布的早期服务；迟到候选保留 Register 与 Initialize 共用的写集。
func (provider *applicationServiceProvider) Initialize(app *App) error {
	var writes serviceBindingWrites
	if err := provider.initializeCandidate(app, &writes); err != nil {
		return err
	}
	return writes.commit(app, func() {})
}

func (provider *applicationServiceProvider) Boot(*App) error {
	if boot, ok := provider.service.(serviceBoot); ok {
		return boot.Boot()
	}
	if boot, ok := provider.service.(serviceBootWithoutError); ok {
		boot.Boot()
	}
	return nil
}

func (provider *applicationServiceProvider) Shutdown(*App) error {
	if shutdown, ok := provider.service.(serviceShutdown); ok {
		return shutdown.Shutdown()
	}
	if shutdown, ok := provider.service.(serviceShutdownWithoutError); ok {
		shutdown.Shutdown()
	}
	return nil
}
