package framework

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/cookie"
	"github.com/zhuhanxin0308/thinkgo/v3/middleware"
)

// TestCreateAppCorsStrictConfiguration 验证应用层 CORS 配置严格解析并在禁用时仍完成校验。
func TestCreateAppCorsStrictConfiguration(t *testing.T) {
	handler, enabled, err := createAppCors(map[string]interface{}{
		"enable":            false,
		"allow_origins":     []interface{}{"https://client.example"},
		"allow_methods":     []interface{}{http.MethodGet, http.MethodPost},
		"allow_headers":     []interface{}{"Content-Type"},
		"expose_headers":    []interface{}{"X-Trace-ID"},
		"allow_credentials": true,
		"max_age":           600,
	})
	if err != nil || enabled || handler == nil {
		t.Fatalf("合法禁用配置仍应构造可复用别名: enabled=%t handler=%v err=%v", enabled, handler, err)
	}
	for _, values := range []map[string]interface{}{
		{"enable": false, "unknown": true},
		{"enable": false, "allow_origins": "https://client.example", "allow_methods": []interface{}{http.MethodGet}},
		{"enable": false, "allow_origins": []interface{}{"https://client.example"}, "allow_methods": []interface{}{http.MethodGet, 7}},
		{"enable": false, "allow_origins": []interface{}{"*"}, "allow_methods": []interface{}{http.MethodGet}, "allow_credentials": true},
	} {
		if _, _, err := createAppCors(values); err == nil {
			t.Fatalf("非法 CORS 配置必须在启动期被拒绝: %#v", values)
		}
	}
}

// TestInitializeInstallsConfiguredCors 验证环境覆盖后的 CORS 在业务中间件前完成预检。
func TestInitializeInstallsConfiguredCors(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	corsConfig := `{
  "enable": false,
  "allow_origins": ["https://default.example"],
  "allow_methods": ["GET", "POST"],
  "allow_headers": ["Content-Type"],
  "expose_headers": ["X-Trace-ID"],
  "allow_credentials": true,
  "max_age": 600
}`
	if err := os.WriteFile(filepath.Join(basePath, "config", "cors.json"), []byte(corsConfig), 0o600); err != nil {
		t.Fatalf("写入 CORS 测试配置失败: %v", err)
	}
	t.Setenv("CORS_ENABLE", "true")
	t.Setenv("CORS_ALLOW_ORIGINS", `["https://client.example"]`)

	app := NewConsoleAppUninitialized(basePath)
	t.Cleanup(func() { _ = app.Close() })
	businessCalled := false
	if err := app.RegisterGlobalMiddleware(func(*fwcontext.Request, func(*fwcontext.Request) *fwcontext.Response) *fwcontext.Response {
		businessCalled = true
		return fwcontext.NewResponse().Code(http.StatusUnauthorized)
	}); err != nil {
		t.Fatalf("注册测试业务中间件失败: %v", err)
	}
	if err := app.Initialize(); err != nil {
		t.Fatalf("初始化 CORS 测试应用失败: %v", err)
	}
	if app.middleware.ResolveAlias("cors") == nil {
		t.Fatal("应用初始化后必须注册 cors 别名")
	}
	raw := httptest.NewRequest(http.MethodOptions, "http://example.com/resource", nil)
	raw.Header.Set("Origin", "https://client.example")
	raw.Header.Set("Access-Control-Request-Method", http.MethodPost)
	raw.Header.Set("Access-Control-Request-Headers", "Content-Type")
	request := fwcontext.MustNewRequest(raw)
	called := false
	response := app.middleware.Then(request, func(*fwcontext.Request) *fwcontext.Response {
		called = true
		return fwcontext.NewResponse().Code(http.StatusOK)
	})
	if businessCalled || called || response.GetStatus() != http.StatusNoContent {
		t.Fatalf("启用的全局 CORS 应在业务中间件前直接完成预检: business=%t endpoint=%t response=%#v", businessCalled, called, response)
	}
	if response.Headers().Get("Access-Control-Allow-Origin") != "https://client.example" {
		t.Fatalf("CORS 环境来源覆盖未生效: %#v", response.Headers())
	}
}

// TestInitializeRejectsInvalidCorsConfiguration 验证非法 CORS 配置会阻止应用启动。
func TestInitializeRejectsInvalidCorsConfiguration(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	invalid := `{
  "enable": true,
  "allow_origins": ["*"],
  "allow_methods": ["GET"],
  "allow_credentials": true
}`
	if err := os.WriteFile(filepath.Join(basePath, "config", "cors.json"), []byte(invalid), 0o600); err != nil {
		t.Fatalf("写入非法 CORS 配置失败: %v", err)
	}
	app, err := initializeTestConsoleApp(t, basePath)
	if err == nil || app.StartupError() == nil || !strings.Contains(app.StartupError().Error(), "初始化 CORS 失败") {
		t.Fatalf("非法 CORS 配置必须形成稳定启动错误: initialize=%v startup=%v", err, app.StartupError())
	}
}

func TestIssue21EnabledCorsRequiresExplicitOrigins(t *testing.T) {
	if _, _, err := createAppCors(map[string]interface{}{"enable": true}); err == nil {
		t.Fatal("CORS enabled without explicit origins")
	}
	for _, origins := range [][]string{{"https://client.example"}, {"*"}} {
		if _, enabled, err := createAppCors(map[string]interface{}{"enable": true, "allow_origins": origins}); err != nil || !enabled {
			t.Fatalf("explicit origins rejected: %v", err)
		}
	}
	if _, enabled, err := createAppCors(nil); err != nil || enabled {
		t.Fatalf("disabled defaults changed: %v", err)
	}
}

func TestIssue21CorsStillRejectsInvalidExplicitPolicies(t *testing.T) {
	for _, values := range []map[string]interface{}{
		{"enable": true, "allow_origins": []string{}},
		{"enable": true, "allow_origins": nil},
		{"enable": true, "allow_origins": []string{""}},
		{"enable": true, "allow_origins": []string{"*"}, "allow_credentials": true},
		{"enable": true, "allow_origins": []interface{}{1}},
	} {
		if _, _, err := createAppCors(values); err == nil {
			t.Fatalf("invalid explicit CORS policy accepted: %#v", values)
		}
	}
}

func TestIssue43AppCSRFPurposeIsolation(t *testing.T) {
	const name = middleware.DefaultCSRFCookieName
	secret := strings.Repeat("k", 32)
	config := cookie.DefaultConfig()
	config.Secret = secret
	factory, err := cookie.NewCookieWithConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	header, err := factory.BuildHeader(name, strings.Repeat("n", 32))
	if err != nil {
		t.Fatal(err)
	}
	signedCookies := (&http.Response{Header: http.Header{"Set-Cookie": {header}}}).Cookies()
	if len(signedCookies) != 1 {
		t.Fatal("expected one generic signed Cookie")
	}
	for _, explicit := range []bool{false, true} {
		mode := "cookie_secret_default"
		rawConfig := map[string]interface{}{}
		if explicit {
			mode = "explicit_same_secret"
			rawConfig["secret"] = secret
		}
		t.Run(mode, func(t *testing.T) {
			handler, err := createAppCSRF(rawConfig, factory)
			if err != nil {
				t.Fatal(err)
			}
			otherInstance, err := createAppCSRF(rawConfig, factory)
			if err != nil {
				t.Fatal(err)
			}
			get := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "https://example.com/", nil))
			response := handler(get, func(*fwcontext.Request) *fwcontext.Response { return fwcontext.NewResponse().Content("ok") })
			current := (&http.Response{Header: response.Headers()}).Cookies()
			if len(current) != 1 {
				t.Fatal("expected one CSRF Cookie")
			}
			for _, test := range []struct {
				name, token string
				status      int
			}{
				{"foreign", signedCookies[0].Value, http.StatusForbidden},
				{"relabeled_foreign", "csrf-v1." + strings.TrimPrefix(signedCookies[0].Value, "v1."), http.StatusForbidden},
				{"current", current[0].Value, http.StatusOK},
			} {
				t.Run(test.name, func(t *testing.T) {
					request := httptest.NewRequest(http.MethodPost, "https://example.com/save", nil)
					request.Header.Set("Origin", "https://example.com")
					request.Header.Set(middleware.DefaultCSRFHeaderName, test.token)
					request.AddCookie(&http.Cookie{Name: name, Value: test.token})
					called := false
					result := otherInstance(fwcontext.MustNewRequest(request), func(*fwcontext.Request) *fwcontext.Response {
						called = true
						return fwcontext.NewResponse().Content("ok")
					})
					if result == nil || result.GetStatus() != test.status || called != (test.status == http.StatusOK) {
						t.Fatalf("application CSRF boundary failed: called=%t response=%v want=%d", called, result, test.status)
					}
				})
			}
		})
	}
}

// TestCreateAppRateLimitStrictConfiguration 验证默认关闭、启用和所有非法配置都在启动期失败。
func TestCreateAppRateLimitStrictConfiguration(t *testing.T) {
	if handler, enabled, err := createAppRateLimit(map[string]interface{}{"enable": false}); err != nil || enabled || handler != nil {
		t.Fatalf("默认关闭限流结果错误: enabled=%t handler=%v err=%v", enabled, handler, err)
	}
	handler, enabled, err := createAppRateLimit(map[string]interface{}{
		"enable":         true,
		"rate":           json.Number("10"),
		"period_seconds": json.Number("1"),
		"burst":          json.Number("20"),
		"max_keys":       json.Number("1000"),
	})
	if err != nil || !enabled || handler == nil {
		t.Fatalf("启用限流失败: enabled=%t handler=%v err=%v", enabled, handler, err)
	}
	invalid := []map[string]interface{}{
		{"enable": true, "unknown": true},
		{"enable": "true"},
		{"enable": true, "rate": json.Number("0")},
		{"enable": true, "period_seconds": json.Number("31536001")},
		{"enable": true, "max_keys": json.Number("10000001")},
	}
	for _, values := range invalid {
		if _, _, err := createAppRateLimit(values); err == nil {
			t.Fatalf("非法限流配置必须被拒绝: %#v", values)
		}
	}
}

// TestCreateAppSecurityHeadersStrictConfiguration 验证启用、安全默认值、未知字段和类型错误契约。
func TestCreateAppSecurityHeadersStrictConfiguration(t *testing.T) {
	handler, enabled, err := createAppSecurityHeaders(map[string]interface{}{"enable": true})
	if err != nil || !enabled || handler == nil {
		t.Fatalf("启用安全响应头失败: enabled=%t handler=%v err=%v", enabled, handler, err)
	}
	if _, _, err := createAppSecurityHeaders(map[string]interface{}{"enable": true, "unknown": true}); err == nil {
		t.Fatal("未知安全响应头字段必须被拒绝")
	}
	if _, _, err := createAppSecurityHeaders(map[string]interface{}{"enable": "true"}); err == nil {
		t.Fatal("错误 enable 类型必须被拒绝")
	}
	if _, _, err := createAppSecurityHeaders(map[string]interface{}{
		"enable":               true,
		"hsts_preload":         true,
		"hsts_max_age_seconds": 1,
	}); !errors.Is(err, middleware.ErrInvalidSecurityHeaders) {
		t.Fatalf("不安全 HSTS preload 必须被拒绝，实际为 %v", err)
	}
}

func TestSecurityHeadersAcceptPlatformIntegerRangeFromJSON(t *testing.T) {
	const key = "hsts_max_age_seconds"
	age := strconv.Itoa(math.MaxInt)
	for _, value := range []interface{}{json.Number(age), int64(math.MaxInt)} {
		handler, _, err := createAppSecurityHeaders(map[string]interface{}{"enable": true, key: value})
		if err != nil {
			t.Fatalf("平台 int 上限应通过安全头配置解析: %v", err)
		}
		req := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "https://example.test/", nil))
		response := handler(req, func(*fwcontext.Request) *fwcontext.Response {
			return fwcontext.NewResponse()
		})
		if got := response.Headers().Get("Strict-Transport-Security"); got != "max-age="+age {
			t.Fatalf("HSTS max-age 未精确保留: %q", got)
		}
	}
	for _, value := range []json.Number{"1.5", "1e3", json.Number(strconv.FormatUint(uint64(math.MaxInt)+1, 10))} {
		if _, _, err := createAppSecurityHeaders(map[string]interface{}{"enable": true, key: value}); err == nil {
			t.Fatalf("非法或越界 HSTS 整数 %q 应被拒绝", value)
		}
	}
}

func TestProductionBrowserHSTSRespectsExplicitConfiguration(t *testing.T) {
	const key = "hsts_max_age_seconds"
	for _, test := range []struct {
		values map[string]any
		want   string
	}{
		{values: map[string]any{key: 0}},
		{values: map[string]any{key: 600}, want: "max-age=600"},
		{values: map[string]any{key: 600, "hsts_include_subdomains": true}, want: "max-age=600; includeSubDomains"},
	} {
		handler, enabled, err := createAppSecurityHeadersForProfile(test.values, SecurityProfileBrowserCookie, true)
		if err != nil || !enabled {
			t.Fatalf("配置生产安全响应头失败: %v", err)
		}
		req := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "https://example.test/", nil))
		response := handler(req, func(*fwcontext.Request) *fwcontext.Response { return fwcontext.NewResponse() })
		if got := response.Headers().Get("Strict-Transport-Security"); got != test.want {
			t.Fatalf("HSTS 显式配置得到 %q，期望 %q", got, test.want)
		}
	}
	if handler, enabled, err := createAppSecurityHeadersForProfile(map[string]any{"enable": false}, SecurityProfileBrowserCookie, true); err != nil || enabled || handler != nil {
		t.Fatalf("显式关闭安全头必须生效: enabled=%t error=%v", enabled, err)
	}
}

// 基础响应头只增强生成项目，不修改浏览器档案，也不会悄悄接受被忽略的完整策略设置。
func TestSecurityHeadersBaselineAndFullPrecedence(t *testing.T) {
	for _, test := range []struct {
		name                    string
		profile                 SecurityProfile
		values                  map[string]any
		baseline, full, invalid bool
	}{
		{name: "existing-default", profile: SecurityProfileStatelessAPI},
		{name: "baseline", profile: SecurityProfileStatelessAPI, values: map[string]any{"baseline": true}, baseline: true},
		{name: "explicit-disable", profile: SecurityProfileBrowserCookie, values: map[string]any{"baseline": true, "enable": false}},
		{name: "explicit-full", profile: SecurityProfileStatelessAPI, values: map[string]any{"baseline": true, "enable": true}, full: true},
		{name: "browser-full", profile: SecurityProfileBrowserCookie, values: map[string]any{"baseline": true}, full: true},
		{name: "not-a-boolean", profile: SecurityProfileStatelessAPI, values: map[string]any{"baseline": "true"}, invalid: true},
		{name: "ambiguous-config", profile: SecurityProfileStatelessAPI, values: map[string]any{"baseline": true, "content_security_policy": "default-src 'self'"}, invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler, enabled, err := createAppSecurityHeadersForProfile(test.values, test.profile, true)
			if test.invalid {
				if err == nil || enabled || handler != nil {
					t.Fatalf("基础策略应报错: enabled=%t err=%v", enabled, err)
				}
				return
			}
			if err != nil || enabled != (test.baseline || test.full) || (handler != nil) != enabled {
				t.Fatalf("策略选择错误: enabled=%t, err=%v", enabled, err)
			}
			if handler == nil {
				return
			}
			raw := httptest.NewRequest(http.MethodGet, "https://example.test/", nil)
			output := handler(fwcontext.MustNewRequest(raw), func(*fwcontext.Request) *fwcontext.Response {
				return fwcontext.NewResponse().HTML("<h1>Welcome</h1>")
			})
			if h := output.Headers(); h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Referrer-Policy") != "strict-origin-when-cross-origin" || (h.Get("Content-Security-Policy") != "") != test.full {
				t.Fatalf("基础头部与浏览器档案混淆: %v", h)
			}
		})
	}
}

func TestAppSecurityHeadersCanonicalConfiguration(t *testing.T) {
	values := map[string]interface{}{
		"enable":                       true,
		"referrer_policy":              "No-Referrer",
		"cross_origin_opener_policy":   "Same-Origin-Allow-Popups",
		"cross_origin_resource_policy": "Same-Site",
		"frame_options":                "sameorigin",
		"content_security_policy":      "script-src 'nonce-AbCdEf0123' https://CDN.example/CaseSensitive",
		"permissions_policy":           `camera=("https://Example.test/CaseSensitive")`,
	}
	handler, enabled, err := createAppSecurityHeaders(values)
	if err != nil || !enabled || handler == nil {
		t.Fatalf("create enabled policy: enabled=%v, handler nil=%v, error=%v", enabled, handler == nil, err)
	}
	writer := httptest.NewRecorder()
	request, err := fwcontext.NewRequest(httptest.NewRequest(http.MethodGet, "https://example.com/", nil), fwcontext.WithResponseWriter(writer))
	if err != nil {
		t.Fatal(err)
	}
	response := handler(request, func(*fwcontext.Request) *fwcontext.Response {
		writer.WriteHeader(http.StatusNoContent)
		return fwcontext.NewResponse()
	})
	result := writer.Result()
	defer result.Body.Close()
	for name, want := range map[string]string{
		"Referrer-Policy":              "no-referrer",
		"Cross-Origin-Opener-Policy":   "same-origin-allow-popups",
		"Cross-Origin-Resource-Policy": "same-site",
		"X-Frame-Options":              "SAMEORIGIN",
		"Content-Security-Policy":      values["content_security_policy"].(string),
		"Permissions-Policy":           values["permissions_policy"].(string),
	} {
		if got := response.Headers().Get(name); got != want {
			t.Errorf("framework %s=%q, want %q", name, got, want)
		}
		if got := result.Header.Get(name); got != want {
			t.Errorf("committed %s=%q, want %q", name, got, want)
		}
	}
	if values["cross_origin_resource_policy"] != "Same-Site" {
		t.Error("application configuration was mutated")
	}
}

func TestAppSecurityHeadersCanonicalizationDoesNotEnableOrRelaxPolicy(t *testing.T) {
	for _, values := range []map[string]interface{}{nil, {}, {"enable": false}, {"cross_origin_resource_policy": "Same-Site"}} {
		handler, enabled, err := createAppSecurityHeaders(values)
		if handler != nil || enabled || err != nil {
			t.Errorf("disabled policy changed: enabled=%v, handler nil=%v, error=%v", enabled, handler == nil, err)
		}
	}
	for _, value := range []string{" Same-Site", "Same-Site\r\nX-Evil: yes", "invalid"} {
		handler, enabled, err := createAppSecurityHeaders(map[string]interface{}{"enable": true, "cross_origin_resource_policy": value})
		if handler != nil || !enabled || !errors.Is(err, middleware.ErrInvalidSecurityHeaders) {
			t.Errorf("invalid policy %q changed: enabled=%v, handler nil=%v, error=%v", value, enabled, handler == nil, err)
		}
	}
}
