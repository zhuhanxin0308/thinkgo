package framework

import (
	"fmt"
	"reflect"
	"sort"

	"github.com/zhuhanxin0308/thinkgo/v3/middleware"
)

// ControllerAction 由 service:discover 生成。形参名和实参都不含接收者，
// 保留请求和服务的位置，变参占最后一个切片。Invoke 为空时仍可按名称绑定。
type ControllerAction struct {
	ParameterNames []string
	Invoke         func(controller any, arguments []reflect.Value) (any, error)
}

// ApplicationComponents 描述 service:discover 为单个业务应用发现的组件。
// 生成代码只声明静态清单，排序、错误包装和生命周期校验统一由框架完成。
type ApplicationComponents struct {
	Services           []interface{}
	Events             EventDefinition
	Middleware         []middleware.Handler
	Providers          map[string]interface{}
	Controllers        map[string]interface{}
	ControllerActions  map[string]map[string]ControllerAction
	Models             map[string]interface{}
	ValidatorFactories map[string]interface{}
	RouteLoader        RouteLoader
}

// GlobalApplicationComponents 描述项目公共扩展，不引用任何子应用包。
type GlobalApplicationComponents struct {
	Services   []interface{}
	Events     EventDefinition
	Middleware []middleware.Handler
	Providers  map[string]interface{}
}

// RegisterGlobalComponents 装配项目公共扩展，保留全局中间件与应用中间件的层级。
func (app *App) RegisterGlobalComponents(components GlobalApplicationComponents) error {
	return app.registerCommonComponents(components, app.RegisterGlobalMiddleware, "全局应用")
}

// RegisterApplicationComponents 按稳定名称顺序装配单个业务应用的全部组件。
func (app *App) RegisterApplicationComponents(components ApplicationComponents) error {
	if err := app.registerCommonComponents(GlobalApplicationComponents{
		Services: components.Services, Events: components.Events,
		Middleware: components.Middleware, Providers: components.Providers,
	}, app.RegisterApplicationMiddleware, "应用"); err != nil {
		return err
	}
	return app.registerTypedApplicationComponents(components)
}

func (app *App) registerCommonComponents(components GlobalApplicationComponents, registerMiddleware func(middleware.Handler) error, scope string) error {
	if app == nil {
		return ErrNilApplication
	}
	for index, service := range components.Services {
		if err := app.Register(service); err != nil {
			return fmt.Errorf("注册第 %d 个%s服务失败: %w", index+1, scope, err)
		}
	}
	if err := app.LoadEvent(components.Events); err != nil {
		return fmt.Errorf("注册%s事件失败: %w", scope, err)
	}
	for _, handler := range components.Middleware {
		if err := registerMiddleware(handler); err != nil {
			return fmt.Errorf("注册%s中间件失败: %w", scope, err)
		}
	}
	for _, name := range sortedComponentNames(components.Providers) {
		var err error
		if name == string(ServiceRequest) {
			err = app.BindFactory(name, components.Providers[name])
		} else {
			err = app.Bind(name, components.Providers[name])
		}
		if err != nil {
			return fmt.Errorf("注册%s容器绑定 %q 失败: %w", scope, name, err)
		}
	}
	return nil
}

func (app *App) registerTypedApplicationComponents(components ApplicationComponents) error {
	for name := range components.ControllerActions {
		if _, ok := components.Controllers[name]; !ok {
			return fmt.Errorf("%w: 动作清单引用了未注册的控制器 %q", ErrInvalidRegistration, name)
		}
	}
	for _, name := range sortedComponentNames(components.Controllers) {
		if err := app.registerController(name, components.Controllers[name], components.ControllerActions[name]); err != nil {
			return fmt.Errorf("注册控制器 %s 失败: %w", name, err)
		}
	}
	for _, name := range sortedComponentNames(components.Models) {
		if err := app.RegisterModel(name, components.Models[name]); err != nil {
			return fmt.Errorf("注册模型 %s 失败: %w", name, err)
		}
	}
	for _, name := range sortedComponentNames(components.ValidatorFactories) {
		serviceName := app.ParseClass("validate", name)
		if err := app.BindFactory(serviceName, components.ValidatorFactories[name]); err != nil {
			return fmt.Errorf("注册验证器 %s 失败: %w", name, err)
		}
	}
	if components.RouteLoader != nil {
		if err := app.RegisterRouteLoader(components.RouteLoader); err != nil {
			return fmt.Errorf("注册应用路由失败: %w", err)
		}
	}
	return nil
}

func sortedComponentNames(values map[string]interface{}) []string {
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
