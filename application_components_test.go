package framework

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/event"
	"github.com/zhuhanxin0308/thinkgo/v3/middleware"
)

type componentTestController struct{}
type componentTestModel struct{}

type componentTestService struct {
	Service
	registered bool
}

func (service *componentTestService) Register() error {
	service.registered = true
	return nil
}

// TestRegisterApplicationComponentsLoadsDiscoveredTypes 验证统一装配器覆盖
// 中间件、Provider、控制器、模型、验证器和延迟路由加载器。
func TestRegisterApplicationComponentsLoadsDiscoveredTypes(t *testing.T) {
	app := NewConsoleAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })
	handler := middleware.Handler(func(request *Request, next func(*Request) *Response) *Response {
		return next(request)
	})
	applicationService := &componentTestService{}
	err := app.RegisterApplicationComponents(ApplicationComponents{
		Services:    []interface{}{applicationService},
		Middleware:  []middleware.Handler{handler},
		Providers:   map[string]interface{}{string(ServiceRequest): func() string { return "request" }, "service.example": "value"},
		Controllers: map[string]interface{}{"Example": &componentTestController{}},
		Models:      map[string]interface{}{"Example": &componentTestModel{}},
		ValidatorFactories: map[string]interface{}{
			"Example": func() interface{} { return &struct{}{} },
		},
		RouteLoader: func(current *App) error {
			current.Route().Get("/components", func() string { return "ok" })
			return nil
		},
	})
	if err != nil {
		t.Fatalf("装配应用组件失败: %v", err)
	}
	if !app.Has(string(ServiceRequest)) || !app.Has("service.example") || !app.Has(app.ParseClass("validate", "Example")) {
		t.Fatal("应用 Provider 或验证器未注册")
	}
	if !applicationService.registered || app.GetService(applicationService) != applicationService || applicationService.App() != app {
		t.Fatalf("应用服务未绑定到当前应用: registered=%t service=%#v app=%p", applicationService.registered, app.GetService(applicationService), applicationService.App())
	}
	if err := app.LoadRoutes(); err != nil {
		t.Fatalf("加载应用组件路由失败: %v", err)
	}
	routes, err := app.Route().Routes()
	if err != nil || len(routes) != 1 {
		t.Fatalf("应用组件路由错误: routes=%#v err=%v", routes, err)
	}
}

// TestRegisterApplicationComponentsReportsInvalidBoundaries 验证空应用和重复控制器
// 保留稳定错误，生成代码无需自行复制错误处理分支。
func TestRegisterApplicationComponentsReportsInvalidBoundaries(t *testing.T) {
	var nilApp *App
	if err := nilApp.RegisterApplicationComponents(ApplicationComponents{}); !errors.Is(err, ErrNilApplication) {
		t.Fatalf("空应用错误不正确: %v", err)
	}
	app := NewConsoleAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })
	if err := app.RegisterApplicationComponents(ApplicationComponents{Services: []interface{}{nil}}); !errors.Is(err, ErrInvalidProvider) {
		t.Fatalf("非法应用服务错误不正确: %v", err)
	}
	components := ApplicationComponents{Controllers: map[string]interface{}{"Duplicate": &componentTestController{}}}
	if err := app.RegisterApplicationComponents(components); err != nil {
		t.Fatalf("首次装配控制器失败: %v", err)
	}
	if err := app.RegisterApplicationComponents(components); err == nil {
		t.Fatal("重复控制器必须阻断组件装配")
	}
}

// TestRegisterGlobalComponents 验证全局注册保持中间件层级与请求工厂生命周期。
func TestRegisterGlobalComponents(t *testing.T) {
	app := NewConsoleAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })
	service := &componentTestService{}
	calls := 0
	err := app.RegisterGlobalComponents(GlobalApplicationComponents{
		Services: []interface{}{service},
		Middleware: []middleware.Handler{func(request *Request, next func(*Request) *Response) *Response {
			return next(request)
		}},
		Providers: map[string]interface{}{
			string(ServiceRequest): func() int { calls++; return calls },
			"shared":               "公共服务",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !service.registered || len(app.snapshotMiddlewareRegistry()) != 1 || len(app.snapshotApplicationMiddlewareRegistry()) != 0 {
		t.Fatal("全局服务或中间件层级不正确")
	}
	for want := 1; want <= 2; want++ {
		value, err := app.Make(string(ServiceRequest))
		if err != nil || value != want {
			t.Fatalf("请求工厂不应变为单例: %v %v", value, err)
		}
	}
}

// TestRegisterGlobalComponentsRejectsInvalidValues 验证非法组件保留明确错误。
func TestRegisterGlobalComponentsRejectsInvalidValues(t *testing.T) {
	var nilApp *App
	if err := nilApp.RegisterGlobalComponents(GlobalApplicationComponents{}); !errors.Is(err, ErrNilApplication) {
		t.Fatal(err)
	}
	for _, components := range []GlobalApplicationComponents{
		{Services: []interface{}{nil}},
		{Middleware: []middleware.Handler{nil}},
		{Providers: map[string]interface{}{serviceKeyApp: "invalid"}},
		{Events: EventDefinition{Subscribe: []event.Subscriber{nil}}},
	} {
		app := NewConsoleAppUninitialized(t.TempDir())
		t.Cleanup(func() { _ = app.Close() })
		if err := app.RegisterGlobalComponents(components); err == nil {
			t.Fatalf("非法全局组件必须报错: %#v", components)
		}
	}
}

type discoveredAlphaModel struct {
	ID int
}

type discoveredBetaModel struct {
	ID int
}

// TestApplicationDiscoveryRegistryAPI 验证自动发现代码只需注册模型和路由
// 加载器，App 会稳定排序模型并只执行一次路由加载生命周期。
func TestApplicationDiscoveryRegistryAPI(t *testing.T) {
	app := NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })
	if err := app.RegisterModel("beta", &discoveredBetaModel{}); err != nil {
		t.Fatalf("注册 beta 模型失败: %v", err)
	}
	if err := app.RegisterModel("alpha", discoveredAlphaModel{}); err != nil {
		t.Fatalf("注册 alpha 模型失败: %v", err)
	}
	types := app.RegisteredModelTypes()
	expectedTypes := []reflect.Type{reflect.TypeOf(discoveredAlphaModel{}), reflect.TypeOf(discoveredBetaModel{})}
	if !reflect.DeepEqual(types, expectedTypes) {
		t.Fatalf("模型类型快照未按注册名稳定排序: actual=%#v expected=%#v", types, expectedTypes)
	}
	types[0] = reflect.TypeOf("")
	if !reflect.DeepEqual(app.RegisteredModelTypes(), expectedTypes) {
		t.Fatal("RegisteredModelTypes 不得暴露注册表内部切片")
	}
	if err := app.RegisterModel("alpha", discoveredAlphaModel{}); !errors.Is(err, ErrDuplicateRegistration) {
		t.Fatalf("重复模型注册必须返回 ErrDuplicateRegistration: %v", err)
	}
	if err := app.RegisterModel("nil", nil); !errors.Is(err, ErrInvalidRegistration) {
		t.Fatalf("nil 模型注册必须返回 ErrInvalidRegistration: %v", err)
	}
	if err := app.RegisterModel("scalar", "model"); !errors.Is(err, ErrInvalidRegistration) {
		t.Fatalf("非结构体模型注册必须返回 ErrInvalidRegistration: %v", err)
	}

	loaded := 0
	if err := app.RegisterRouteLoader(func(current *App) error {
		loaded++
		current.Route().Get("discovered", "index/discovered")
		return nil
	}); err != nil {
		t.Fatalf("注册路由加载器失败: %v", err)
	}
	if err := app.LoadRoutes(); err != nil {
		t.Fatalf("加载自动发现路由失败: %v", err)
	}
	if err := app.LoadRoutes(); err != nil || loaded != 1 {
		t.Fatalf("路由加载生命周期必须只执行一次: loaded=%d err=%v", loaded, err)
	}
	request := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "http://example.com/discovered", nil))
	matched, _, err := app.Route().Match(request)
	if err != nil || matched == nil || matched.Handler() != "index/discovered" {
		t.Fatalf("自动发现路由未进入 Route facade: route=%#v err=%v", matched, err)
	}

	if err := app.RegisterRouteLoader(nil); !errors.Is(err, ErrInvalidRegistration) {
		t.Fatalf("nil 路由加载器必须返回 ErrInvalidRegistration: %v", err)
	}
	var nilApp *App
	if err := nilApp.RegisterModel("model", discoveredAlphaModel{}); !errors.Is(err, ErrNilApplication) {
		t.Fatalf("nil App.RegisterModel 错误: %v", err)
	}
	if err := nilApp.RegisterRouteLoader(func(*App) error { return nil }); !errors.Is(err, ErrNilApplication) {
		t.Fatalf("nil App.RegisterRouteLoader 错误: %v", err)
	}
	if nilApp.RegisteredModelTypes() != nil {
		t.Fatal("nil App.RegisteredModelTypes 必须返回 nil")
	}
}
