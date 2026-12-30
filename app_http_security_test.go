package framework

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/cookie"
	"github.com/zhuhanxin0308/thinkgo/v3/middleware"
)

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
