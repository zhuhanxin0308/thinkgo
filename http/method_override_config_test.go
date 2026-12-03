package http

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

func TestMethodOverrideOptOutHTTPPaths(t *testing.T) {
	for _, setting := range []struct{ name, option, want string }{
		{"unset", "", "PATCH/POST"},
		{"enabled", `,"method_override":true`, "PATCH/POST"},
		{"disabled", `,"method_override":false`, "POST/POST"},
	} {
		t.Run(setting.name, func(t *testing.T) {
			base := t.TempDir()
			writeNativeHTTPConfig(t, base, `{"app_env":"test","default_app":"index","server":{"port":8080`+setting.option+`}}`)
			app := framework.NewConsoleAppUninitialized(base)
			t.Cleanup(func() { _ = app.Close() })
			loader := func(current *framework.App) error {
				return current.RegisterRouteLoader(func(app *framework.App) error {
					report := func(request *fwcontext.Request) string { return request.Method() + "/" + request.Method(true) }
					app.Route().Post("note", report)
					app.Route().Patch("note", report)
					return nil
				})
			}
			if err := app.RegisterApplications(func(*framework.App) error { return nil }, framework.ApplicationDefinition{Name: "index", Register: loader}, framework.ApplicationDefinition{Name: "admin", Register: loader}); err != nil {
				t.Fatal(err)
			}
			kernel, err := NewHttp(app)
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{"/index/note", "/admin/note"} {
				for _, direct := range []bool{false, true} {
					w := serveGeneratedSkeletonRequest(t, kernel, http.MethodPost, path, direct, http.Header{"X-Http-Method-Override": []string{"PATCH"}})
					if w.Code != http.StatusOK || w.Body.String() != setting.want {
						t.Fatalf("direct=%v %s: %d %q, want %q", direct, path, w.Code, w.Body.String(), setting.want)
					}
				}
			}
		})
	}
}

func TestMethodOverrideConfigurationMustBeBoolean(t *testing.T) {
	for _, value := range []any{nil, "false", 0} {
		_, _, err := parseHTTPApplicationConfig(map[string]any{"server": map[string]any{"method_override": value}})
		if !errors.Is(err, ErrInvalidHTTPConfig) {
			t.Fatalf("method_override=%#v: %v", value, err)
		}
	}
}

func TestMethodOverrideOptOutDoesNotDisableSetMethod(t *testing.T) {
	raw := httptest.NewRequest(http.MethodPost, "http://localhost/note", nil)
	raw.Header.Set("X-HTTP-Method-Override", http.MethodPatch)
	req := fwcontext.MustNewRequest(raw, fwcontext.WithoutClientMethodOverride)
	if req.Method() != http.MethodPost {
		t.Fatalf("客户端覆写未禁用: %s", req.Method())
	}
	req.SetMethod(http.MethodPut)
	if req.Method() != http.MethodPut || req.Method(true) != http.MethodPost || raw.Method != http.MethodPost {
		t.Fatalf("服务端显式设置或原始方法错误: %s/%s/%s", req.Method(), req.Method(true), raw.Method)
	}
}
