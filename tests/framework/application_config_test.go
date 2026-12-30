package framework_test

import (
	"os"
	"path/filepath"
	"testing"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/log"
	"github.com/zhuhanxin0308/thinkgo/v3/route"
)

// 从业务项目的公开入口验证相同的缓存键、日志通道和路由设置在两个应用中互不干扰。
func TestApplicationConfigIsolationThroughPublicAPI(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"config/app.json":             `{"app_env":"test","default_app":"admin"}`,
		"config/cache.json":           `{"default":"disk","stores":{"disk":{"type":"file","path":"runtime/cache"}}}`,
		"config/log.json":             `{"default":"file","level":["error"],"channels":{"file":{"type":"file","path":"runtime/log"}}}`,
		"config/route.json":           `{"url_route_must":true}`,
		"config/middleware.json":      `{"alias":{"rescue":"recovery"},"priority":["rescue"]}`,
		"app/admin/config/route.json": `{"url_route_must":false}`,
		"app/api/config/log.json":     `{"level":["info"]}`,
	}
	for name, content := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	project := framework.NewConsoleAppUninitialized(root)
	t.Cleanup(func() {
		if err := project.Close(); err != nil {
			t.Error(err)
		}
	})
	register := func(app *framework.App) error {
		return app.Config().Set("app.application_marker", app.CurrentApplicationName())
	}
	if err := project.RegisterApplications(func(app *framework.App) error {
		return app.Config().Set("app.project_marker", "shop")
	},
		framework.ApplicationDefinition{Name: "admin", Register: register},
		framework.ApplicationDefinition{Name: "api", Register: register},
	); err != nil {
		t.Fatal(err)
	}
	apps, err := project.BuildApplications()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"admin", "api"} {
		app := apps[name]
		if err := app.Initialize(); err != nil {
			t.Fatalf("初始化 %s 失败，错误 %v", name, err)
		}
		if app.Config().GetString("app.project_marker") != "shop" || app.Config().GetString("app.application_marker") != name {
			t.Fatalf("%s 的全局或应用注册回调未生效", name)
		}
		if err := app.Cache().Set("owner", name); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"admin", "api"} {
		app := apps[name]
		if value, found, err := app.Cache().Get("owner"); err != nil || !found || value != name {
			t.Fatalf("%s 缓存读取结果 %v，错误 %v", name, value, err)
		}
		if app.Log().IsLevelEnabled(log.LevelInfo) != (name == "api") {
			t.Errorf("%s 日志级别未按应用配置生效", name)
		}
		if app.Middleware().ResolveAlias("rescue") == nil {
			t.Errorf("%s 缺少中间件别名", name)
		}
		router, err := framework.ResolveServiceAs[*route.Router](app, framework.ServiceRoute)
		if err != nil || router.AutoRouteEnabled() != (name == "admin") {
			t.Errorf("%s 自动路由配置不符，错误 %v", name, err)
		}
	}
}
