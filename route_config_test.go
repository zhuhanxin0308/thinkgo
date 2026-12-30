package framework

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/route"
)

// TestRouteAssemblyUsesContainerRouter 验证路由配置装配到容器中的路由器，而不是固定写入旧的公开字段。
func TestRouteAssemblyUsesContainerRouter(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	app := NewAppUninitialized(basePath)
	t.Cleanup(func() { _ = app.Close() })

	if err := app.config.Set("route", map[string]interface{}{
		"url_case_sensitive":   false,
		"route_complete_match": true,
		"remove_slash":         true,
		"url_route_must":       false,
		"default_controller":   "Home",
		"default_action":       "index",
	}); err != nil {
		t.Fatalf("设置测试路由配置失败: %v", err)
	}
	if err := app.config.Set("app.operational_routes_enable", true); err != nil {
		t.Fatalf("启用测试运维路由失败: %v", err)
	}
	replacement := route.NewRouter()
	app.Instance(string(ServiceRoute), replacement)

	if err := app.Initialize(); err != nil {
		t.Fatalf("初始化测试应用失败: %v", err)
	}

	request := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "http://example.com/", nil))
	matched, _, err := replacement.Match(request)
	if err != nil || matched == nil {
		t.Fatalf("容器路由器未应用自动路由配置: route=%#v err=%v", matched, err)
	}
	if handler, ok := matched.Handler().(string); !ok || handler != "Home/index" {
		t.Fatalf("容器路由器未应用默认控制器和动作: handler=%#v", matched.Handler())
	}
	if app.route != replacement {
		t.Fatal("显式替换后的路由服务应与应用内部快照保持一致")
	}

	routes, err := replacement.Routes()
	if err != nil {
		t.Fatalf("读取容器路由器快照失败: %v", err)
	}
	if !hasRoutePath(routes, OperationalLivenessPath) {
		t.Fatal("运维路由应注册到容器中的路由器")
	}
}

func hasRoutePath(routes []route.RouteInfo, target string) bool {
	for _, current := range routes {
		if current.Path == target {
			return true
		}
	}
	return false
}

// TestRouteLoaderPanicBecomesStartupError 验证路由注册回调 panic 不会直接击穿应用构造过程。
func TestRouteLoaderPanicBecomesStartupError(t *testing.T) {
	err := safeLoadRoutes(func(app *App) error { panic("route panic") }, &App{})
	if !errors.Is(err, ErrRegistrationCallbackPanic) {
		t.Fatalf("路由加载 panic 应返回 ErrRegistrationCallbackPanic，实际为 %v", err)
	}
	loaderErr := errors.New("route load failed")
	if err := safeLoadRoutes(func(app *App) error { return loaderErr }, &App{}); !errors.Is(err, loaderErr) {
		t.Fatalf("路由加载错误应原样返回，实际为 %v", err)
	}
}

// 路由和中间件配置各自报告错误，装配阶段不能丢掉先前的诊断。
func TestApplicationCollectsRouteAndMiddlewareErrors(t *testing.T) {
	base := t.TempDir()
	writeTestAppConfigFiles(t, base)
	app := NewAppUninitialized(base)
	t.Cleanup(func() { _ = app.Close() })
	if err := app.config.Set("route", map[string]any{"url_route_must": "invalid", "default_controller": ""}); err != nil {
		t.Fatal(err)
	}
	if err := app.config.Set("middleware", map[string]any{"alias": map[string]any{"a": "b", "b": "a"}}); err != nil {
		t.Fatal(err)
	}
	if err := app.Initialize(); err == nil {
		t.Fatal("非法配置未阻止应用启动")
	}
	err := app.StartupError()
	for _, fragment := range []string{"route.url_route_must", "route.default_controller", "middleware.alias", "循环引用"} {
		if err == nil || !strings.Contains(err.Error(), fragment) {
			t.Fatalf("启动诊断缺少 %q，实际错误 %v", fragment, err)
		}
	}
}
