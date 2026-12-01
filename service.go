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

var errApplicationServiceOwned = fmt.Errorf("%w: 服务实例已经由其他应用注册", ErrInvalidProvider)

// 归属字段由此锁保护，锁不随业务服务值复制。业务回调始终在锁外执行。
var serviceOwnershipMu sync.RWMutex

// Service 是应用服务基类，对应 ThinkPHP 的 think\Service。
// 业务服务嵌入该类型后即可在无参数 Register、Boot 中取得当前 App。
// 同一基类实例在前一应用的生命周期结束后才可移交，按值复制的独立基类可分别注册。
type Service struct {
	application *App
	published   *App
	claimant    *Service
	claims      int
}

// App 返回当前服务所属应用。
func (service *Service) App() *App {
	if service == nil {
		return nil
	}
	serviceOwnershipMu.RLock()
	defer serviceOwnershipMu.RUnlock()
	if service.claims != 0 {
		return service.application
	}
	return service.published
}

func (service *Service) serviceBase() *Service { return service }

// 引用计数支持同一应用的不同服务嵌入同一基类；最后一个关闭回调返回后才允许移交。
func (service *Service) claimApplication(app *App) error {
	serviceOwnershipMu.Lock()
	defer serviceOwnershipMu.Unlock()
	if service.claimant != service {
		// 值副本继承原先可见的应用，但不能继承另一基类地址的注册次数。
		service.claimant = service
		service.claims = 0
	}
	if service.claims != 0 && service.application != app {
		return errApplicationServiceOwned
	}
	service.application = app
	service.claims++
	return nil
}

func (provider *applicationServiceProvider) releaseApplication() {
	if service := provider.base; service != nil {
		serviceOwnershipMu.Lock()
		service.claims--
		if service.claims == 0 {
			service.application = nil
			service.claimant = nil
		}
		serviceOwnershipMu.Unlock()
		provider.base = nil
	}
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

// Register 注册 ThinkPHP 风格应用服务。force 允许在 Boot 前替换同类型实例。
// 已进入初始化阶段的旧实例仍在候选实例初始化成功后才被替换。
// 首次初始化与替换争用生命周期阶段时，可在该阶段结束后重试替换。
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
	return app.registerApplicationServiceProvider(&applicationServiceProvider{service: service}, previous)
}

// GetService 按实例类型或 *导入路径.类型名查找应用服务。
// 兼容短名 *包名.类型名按注册顺序返回首项；完整路径无法区分函数局部类型时返回 nil。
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
	var fullMatch *applicationServiceProvider
	var fullCount int
	for _, current := range services {
		serviceType := reflect.TypeOf(current.service)
		if serviceType == targetType || byName && serviceType.String() == name {
			return current
		}
		if !byName {
			continue
		}
		element := serviceType.Elem()
		if element.Name() != "" && name == "*"+element.PkgPath()+"."+element.Name() {
			fullMatch = current
			fullCount++
		}
	}
	if fullCount == 1 {
		return fullMatch
	}
	return nil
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
	if _, ok := service.(serviceRegister); ok {
		return nil
	}
	if _, ok := service.(serviceRegisterWithoutError); ok {
		return nil
	}
	return fmt.Errorf("%w: 应用服务 %T 必须实现 Register() 或 Register() error", ErrInvalidProvider, service)
}

func (provider *applicationServiceProvider) Register(app *App) error {
	if provider == nil || provider.service == nil {
		return fmt.Errorf("%w: 应用服务不能为空", ErrInvalidProvider)
	}
	if binder, ok := provider.service.(interface{ serviceBase() *Service }); ok {
		if base := binder.serviceBase(); base != nil {
			if err := base.claimApplication(app); err != nil {
				return err
			}
			provider.base = base
		}
	}
	if register, ok := provider.service.(serviceRegister); ok {
		return register.Register()
	}
	provider.service.(serviceRegisterWithoutError).Register()
	return nil
}

func (provider *applicationServiceProvider) Initialize(*App) error {
	if initialize, ok := provider.service.(serviceInitialize); ok {
		return initialize.Initialize()
	}
	if initialize, ok := provider.service.(serviceInitializeWithoutError); ok {
		initialize.Initialize()
	}
	return nil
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
	defer provider.releaseApplication()
	if shutdown, ok := provider.service.(serviceShutdown); ok {
		return shutdown.Shutdown()
	}
	if shutdown, ok := provider.service.(serviceShutdownWithoutError); ok {
		shutdown.Shutdown()
	}
	return nil
}
