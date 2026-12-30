package httpconfig

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/config"
	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/route"
)

// TestRouteConfigIsAppliedToRuntimeRouter 验证 route.json 的自动路由、默认控制器动作和控制器层配置真正参与匹配。
func TestRouteConfigIsAppliedToRuntimeRouter(t *testing.T) {
	cfg, router := config.NewConfig(), route.NewRouter()
	cfg.Set("route", map[string]interface{}{
		"url_route_must":       false,
		"url_case_sensitive":   false,
		"route_complete_match": false,
		"default_controller":   "Home",
		"default_action":       "main",
		"controller_layer":     "admin",
		"url_html_suffix":      "html",
		"remove_slash":         false,
	})

	var configErr error
	ApplyRoutes(cfg.GetMap("route"), router, func(err error) { configErr = errors.Join(configErr, err) })
	if startupErr := configErr; startupErr != nil {
		t.Fatalf("合法路由配置不应产生启动错误: %v", startupErr)
	}
	registered, err := router.Get("/Users", "Users/Index")
	if err != nil {
		t.Fatalf("注册配置路由失败: %v", err)
	}
	if err = registered.WithName("users.index"); err != nil {
		t.Fatalf("设置命名路由失败: %v", err)
	}

	matched, _, err := router.Match(fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "http://example.com/", nil)))
	if err != nil || matched == nil {
		t.Fatalf("自动路由配置未匹配根路径: route=%#v err=%v", matched, err)
	}
	if handler, ok := matched.Handler().(string); !ok || handler != "Home/main" {
		t.Fatalf("默认控制器和动作未生效: handler=%#v", matched.Handler())
	}
	if matched.ControllerLayer() != "admin" {
		t.Fatalf("控制器层未生效: %q", matched.ControllerLayer())
	}

	if matched, _, err = router.Match(fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "http://example.com/users/extra", nil))); err != nil || matched == nil {
		t.Fatalf("大小写不敏感或前缀匹配未生效: route=%#v err=%v", matched, err)
	}
	if generated, err := router.URL("users.index", nil); err != nil || generated != "/Users.html" {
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
			cfg, router := config.NewConfig(), route.NewRouter()
			if tc.values != nil {
				if err := cfg.Set("route", tc.values); err != nil {
					t.Fatal(err)
				}
			}
			var configErr error
			ApplyRoutes(cfg.GetMap("route"), router, func(err error) { configErr = errors.Join(configErr, err) })
			if got := configErr; (got != nil) != tc.wantError {
				t.Fatalf("startup error=%v wantError=%v", got, tc.wantError)
			}
			if got := router.AutoRouteEnabled(); got != tc.wantAuto {
				t.Errorf("automatic dispatch=%v want=%v", got, tc.wantAuto)
			}
			request := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "http://example.com/user/delete", nil))
			matched, _, err := router.Match(request)
			if err != nil || (matched != nil) != tc.wantAuto {
				t.Fatalf("route=%v err=%v wantAuto=%v", matched, err, tc.wantAuto)
			}
			if tc.wantAuto && (!matched.IsAuto() || matched.Handler() != "user/delete") {
				t.Fatal("explicit opt-in lost its dispatch behavior")
			}
		})
	}
}

func TestInvalidRouteFieldsAreReportedIndividually(t *testing.T) {
	fields := map[string]any{
		"unknown": true, "url_case_sensitive": 2, "route_complete_match": "bad",
		"remove_slash": nil, "controller_suffix": 0, "action_suffix": true,
		"action_bind_param": "unknown", "url_html_suffix": 1, "default_route_pattern": false,
		"controller_layer": 1, "default_controller": "", "default_action": " ", "url_route_must": 1,
	}
	var failures []error
	ApplyRoutes(fields, route.NewRouter(), func(err error) { failures = append(failures, err) })
	if len(failures) != len(fields) {
		t.Fatalf("错误数 %d，期望 %d，详情 %v", len(failures), len(fields), failures)
	}
	report := errors.Join(failures...).Error()
	for field := range fields {
		if !strings.Contains(report, field) {
			t.Errorf("诊断缺少字段 %q", field)
		}
	}
}

func TestRouteConfigRejectsChangesAfterFreeze(t *testing.T) {
	router := route.NewRouter()
	if err := router.Freeze(); err != nil {
		t.Fatal(err)
	}
	fields := map[string]any{
		"url_case_sensitive": "1", "route_complete_match": "0", "remove_slash": true,
		"controller_layer": "admin", "default_controller": "Home", "default_action": "main",
		"url_html_suffix": "html", "default_route_pattern": "[a-z]+", "url_route_must": false,
	}
	var failures []error
	ApplyRoutes(fields, router, func(err error) { failures = append(failures, err) })
	if len(failures) != len(fields) || router.AutoRouteEnabled() {
		t.Fatalf("冻结后不应允许修改路由配置，实际错误 %v", failures)
	}
}
