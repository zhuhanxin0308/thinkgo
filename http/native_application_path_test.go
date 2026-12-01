package http

import (
	stdhttp "net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3"
	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

// TestNativeApplicationKeepsResourceNames 验证从全局中间件到应用路由，只有应用前缀会被移除。
func TestNativeApplicationKeepsResourceNames(t *testing.T) {
	for _, mode := range []struct {
		name, host, prefix, app string
		single                  bool
	}{
		{"single", "www.example.com", "", "index", true},
		{"named", "www.example.com", "/index", "index", false},
		{"mapped", "www.example.com", "/backend", "admin", false},
		{"domain", "admin.example.com", "", "admin", false},
	} {
		t.Run(mode.name, func(t *testing.T) {
			base := t.TempDir()
			config := `{"app_env":"test","default_app":"index"}`
			if !mode.single {
				config = `{"app_env":"test","default_app":"index","app_map":{"backend":"admin"},"domain_bind":{"admin.example.com":"admin"}}`
			}
			writeNativeHTTPConfig(t, base, config)
			app := framework.NewConsoleAppUninitialized(base)
			t.Cleanup(func() { _ = app.Close() })
			register := func(child *framework.App) error {
				if err := child.RegisterApplicationMiddleware(func(req *fwcontext.Request, next func(*fwcontext.Request) *fwcontext.Response) *fwcontext.Response {
					path := req.Pathinfo()
					return next(req).Header("X-Application-Path", path)
				}); err != nil {
					return err
				}
				return child.RegisterRouteLoader(func(routed *framework.App) error {
					routed.Route().Get("/reports/:name", func(req *fwcontext.Request) *fwcontext.Response {
						application, _ := req.ApplicationContext()
						return fwcontext.NewResponse().Content(req.Route("name")).
							Header("X-Original-Path", application.OriginalPath()).Header("X-Rewritten-Path", application.RewrittenPath()).
							Header("X-Path", req.Path()).Header("X-Request-URI", req.Raw().RequestURI).
							Header("X-Root", req.Root()).Header("X-Application", application.Name())
					}).Pattern(map[string]string{"name": `[^/]+`})
					return nil
				})
			}
			apps := []framework.ApplicationDefinition{{Name: "index", Register: register}}
			if !mode.single {
				apps = append(apps, framework.ApplicationDefinition{Name: "admin", Register: register})
			}
			if err := app.RegisterApplications(nativeHTTPGlobalLoader, apps...); err != nil {
				t.Fatal(err)
			}
			kernel, err := NewHttp(app)
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"basic", "discount-50%", "report?final", "report%20final", "report final", "报表"} {
				t.Run(name, func(t *testing.T) {
					const query = "page=2&tag=a%26b"
					path := "/reports/" + name
					original := mode.prefix + path
					target := &url.URL{Path: original, RawQuery: query}
					req := httptest.NewRequest(stdhttp.MethodGet, target.RequestURI(), nil)
					req.Host = mode.host
					rec := httptest.NewRecorder()
					kernel.ServeHTTP(rec, req)
					if rec.Code != stdhttp.StatusOK || rec.Body.String() != name {
						t.Fatalf("资源名错误: status=%d body=%q want=%q", rec.Code, rec.Body.String(), name)
					}
					for header, want := range map[string]string{
						"X-Application": mode.app, "X-Root": mode.prefix, "X-Original-Path": original,
						"X-Global-Path": strings.TrimPrefix(original, "/"), "X-Application-Path": strings.TrimPrefix(path, "/"),
						"X-Path": path, "X-Rewritten-Path": path,
					} {
						if got := rec.Header().Get(header); got != want {
							t.Errorf("%s = %q, want %q", header, got, want)
						}
					}
					rewritten, err := url.ParseRequestURI(rec.Header().Get("X-Request-URI"))
					if err != nil || rewritten.Path != path || rewritten.RawQuery != query {
						t.Errorf("请求 URI 往返错误: url=%v err=%v", rewritten, err)
					}
				})
			}
			t.Run("Run", func(t *testing.T) {
				const name = "quarter%20report?draft"
				target := &url.URL{Path: mode.prefix + "/reports/" + name, ForceQuery: true}
				raw := httptest.NewRequest(stdhttp.MethodGet, target.RequestURI(), nil)
				raw.Host = mode.host
				req := fwcontext.MustNewRequest(raw)
				response := kernel.Run(req)
				defer kernel.End(response)
				if response.GetStatus() != stdhttp.StatusOK || response.GetContent() != name || !req.Raw().URL.ForceQuery {
					t.Errorf("直接分发丢失资源名或空查询: status=%d body=%q uri=%q", response.GetStatus(), response.GetContent(), req.Raw().RequestURI)
				}
			})
		})
	}
}
