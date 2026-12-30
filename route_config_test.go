package framework

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/config"
	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/route"
)

// TestRouteConfigIsAppliedToRuntimeRouter 验证 route.json 的自动路由、默认控制器动作和控制器层配置真正参与匹配。
func TestRouteConfigIsAppliedToRuntimeRouter(t *testing.T) {
	app := &App{config: config.NewConfig(), route: route.NewRouter()}
	app.config.Set("route", map[string]interface{}{
		"url_route_must":       false,
		"url_case_sensitive":   false,
		"route_complete_match": false,
		"default_controller":   "Home",
		"default_action":       "main",
		"controller_layer":     "admin",
		"url_html_suffix":      "html",
		"remove_slash":         false,
	})

	app.applyRouteConfig()
	if startupErr := app.StartupError(); startupErr != nil {
		t.Fatalf("合法路由配置不应产生启动错误: %v", startupErr)
	}
	registered, err := app.route.Get("/Users", "Users/Index")
	if err != nil {
		t.Fatalf("注册配置路由失败: %v", err)
	}
	if err = registered.WithName("users.index"); err != nil {
		t.Fatalf("设置命名路由失败: %v", err)
	}

	matched, _, err := app.route.Match(fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "http://example.com/", nil)))
	if err != nil || matched == nil {
		t.Fatalf("自动路由配置未匹配根路径: route=%#v err=%v", matched, err)
	}
	if handler, ok := matched.Handler().(string); !ok || handler != "Home/main" {
		t.Fatalf("默认控制器和动作未生效: handler=%#v", matched.Handler())
	}
	if matched.ControllerLayer() != "admin" {
		t.Fatalf("控制器层未生效: %q", matched.ControllerLayer())
	}

	if matched, _, err = app.route.Match(fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "http://example.com/users/extra", nil))); err != nil || matched == nil {
		t.Fatalf("大小写不敏感或前缀匹配未生效: route=%#v err=%v", matched, err)
	}
	if generated, err := app.route.URL("users.index", nil); err != nil || generated != "/Users.html" {
		t.Fatalf("默认 URL 后缀未生效: url=%q err=%v", generated, err)
	}
}

func TestIssue17RouteConfigurationDefaultsToMustRoute(t *testing.T) {
	for _, tc := range []struct {
		name                string
		values              map[string]interface{}
		wantAuto, wantError bool
	}{
		{name: "missing"},
		{name: "empty", values: map[string]interface{}{}},
		{name: "unrelated_option", values: map[string]interface{}{"url_html_suffix": "html"}},
		{name: "explicit_must", values: map[string]interface{}{"url_route_must": true}},
		{name: "explicit_auto", values: map[string]interface{}{"url_route_must": false}, wantAuto: true},
		{name: "text_true", values: map[string]interface{}{"url_route_must": "true"}},
		{name: "text_false", values: map[string]interface{}{"url_route_must": "false"}, wantAuto: true},
		{name: "invalid_bool", values: map[string]interface{}{"url_route_must": "invalid"}, wantError: true},
		{name: "null", values: map[string]interface{}{"url_route_must": nil}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := &App{config: config.NewConfig(), route: route.NewRouter()}
			if tc.values != nil {
				if err := app.config.Set("route", tc.values); err != nil {
					t.Fatal(err)
				}
			}
			app.applyRouteConfig()
			if got := app.StartupError(); (got != nil) != tc.wantError {
				t.Fatalf("startup error=%v wantError=%v", got, tc.wantError)
			}
			if got := app.route.AutoRouteEnabled(); got != tc.wantAuto {
				t.Errorf("automatic dispatch=%v want=%v", got, tc.wantAuto)
			}
			request := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "http://example.com/user/delete", nil))
			matched, _, err := app.route.Match(request)
			if err != nil || (matched != nil) != tc.wantAuto {
				t.Fatalf("route=%v err=%v wantAuto=%v", matched, err, tc.wantAuto)
			}
			if tc.wantAuto && (!matched.IsAuto() || matched.Handler() != "user/delete") {
				t.Fatal("explicit opt-in lost its dispatch behavior")
			}
		})
	}
}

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
