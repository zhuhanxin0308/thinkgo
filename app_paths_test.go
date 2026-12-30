package framework

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/filesystem"
)

func TestSingleApplicationPathsMatchThinkPHPDirectories(t *testing.T) {
	basePath := t.TempDir()
	app := NewAppUninitialized(basePath)
	want := map[string]string{
		"root":    basePath,
		"base":    filepath.Join(basePath, "app"),
		"app":     filepath.Join(basePath, "app"),
		"config":  filepath.Join(basePath, "config"),
		"route":   filepath.Join(basePath, "route"),
		"lang":    filepath.Join(basePath, "app", "lang"),
		"view":    filepath.Join(basePath, "view"),
		"runtime": filepath.Join(basePath, "runtime"),
	}
	got := map[string]string{
		"root":    app.GetRootPath(),
		"base":    app.GetBasePath(),
		"app":     app.GetAppPath(),
		"config":  app.GetConfigPath(),
		"route":   app.GetRoutePath(),
		"lang":    app.ApplicationLangPath(),
		"view":    app.ApplicationViewPath(),
		"runtime": app.ApplicationRuntimePath(),
	}
	for name, expected := range want {
		if actual := got[name]; actual != expected {
			t.Fatalf("%s 路径错误: got %q, want %q", name, actual, expected)
		}
	}
}

func TestApplicationStoragePathRejectsEscapeAndScopesRelativePaths(t *testing.T) {
	basePath := t.TempDir()
	app := NewAppUninitialized(basePath)

	resolved, err := app.resolveStoragePath(filepath.ToSlash(filepath.Join(".", "runtime", "cache")))
	if err != nil {
		t.Fatalf("默认运行时缓存路径解析失败: %v", err)
	}
	if expected := filepath.Join(app.ApplicationRuntimePath(), "cache"); resolved != expected {
		t.Fatalf("默认运行时路径未归属当前应用: got %q, want %q", resolved, expected)
	}

	outsideCases := []string{"../outside", "runtime/../outside", "runtime\tcache"}
	for _, configuredPath := range outsideCases {
		if _, err := app.resolveStoragePath(configuredPath); err == nil {
			t.Fatalf("非法运行时路径应返回错误: %q", configuredPath)
		}
	}

	externalPath := filepath.Join(basePath, "external-cache")
	resolved, err = app.resolveStoragePath(externalPath)
	if err != nil {
		t.Fatalf("显式绝对路径解析失败: %v", err)
	}
	if resolved != externalPath {
		t.Fatalf("显式绝对路径不应被改写: got %q, want %q", resolved, externalPath)
	}
	if _, err := os.Stat(resolved); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("路径解析不应提前创建目录: %v", err)
	}
}

func TestSetAppPathChangesOnlyExplicitApplicationDirectory(t *testing.T) {
	basePath := t.TempDir()
	app := NewAppUninitialized(basePath)
	customPath := filepath.Join(basePath, "custom-app")
	if err := app.SetAppPath(customPath); err != nil {
		t.Fatalf("设置应用目录失败: %v", err)
	}
	if app.GetAppPath() != customPath {
		t.Fatalf("应用目录未更新: got %q, want %q", app.GetAppPath(), customPath)
	}
	if app.GetConfigPath() != filepath.Join(basePath, "config") {
		t.Fatal("显式应用目录不能改变根配置目录")
	}
	if app.ApplicationViewPath() != filepath.Join(basePath, "view") {
		t.Fatal("单应用视图目录必须保持为根 view")
	}
}

// TestNativeApplicationPathsMatchThinkPHPMultiApp 验证应用选择完成前后，
// route、view 和 runtime 都稳定指向 app/<name> 与 runtime/<name>。
func TestNativeApplicationPathsMatchThinkPHPMultiApp(t *testing.T) {
	basePath := t.TempDir()
	if err := os.MkdirAll(filepath.Join(basePath, "app", "index"), 0o755); err != nil {
		t.Fatalf("创建原生应用目录失败: %v", err)
	}
	app := NewAppUninitialized(basePath)
	if err := app.RegisterApplications(
		func(*App) error { return nil },
		ApplicationDefinition{Name: "index", Register: func(*App) error { return nil }},
	); err != nil {
		t.Fatalf("注册原生应用失败: %v", err)
	}
	if got := app.GetRoutePath(); got != filepath.Join(basePath, "app", "index", "route") {
		t.Fatalf("原生应用路由目录错误: %q", got)
	}
	if got := app.ApplicationViewPath(); got != filepath.Join(basePath, "app", "index", "view") {
		t.Fatalf("原生应用视图目录错误: %q", got)
	}
	if err := app.SetRuntimePath(filepath.Join(basePath, "runtime", "index")); err != nil {
		t.Fatalf("设置原生应用运行目录失败: %v", err)
	}
	if got := app.GetRuntimePath(); got != filepath.Join(basePath, "runtime", "index") {
		t.Fatalf("原生应用运行目录错误: %q", got)
	}
}

// TestAppFilesystemMatchesThinkPHPDefaults 验证应用无需业务装配代码即可使用
// runtime/storage 默认磁盘和 public/storage 公共磁盘。
func TestAppFilesystemMatchesThinkPHPDefaults(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	app, err := BuildApp(basePath)
	if err != nil {
		t.Fatalf("构建测试应用失败: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })

	manager := app.Filesystem()
	if manager == nil || manager.GetDefaultDriver() != "local" {
		t.Fatalf("文件系统门面未安装默认磁盘: %#v", manager)
	}
	resolved, err := ResolveServiceAs[*filesystem.Filesystem](app, ServiceFilesystem)
	if err != nil || resolved != manager {
		t.Fatalf("容器文件系统与 App 门面不是同一实例: resolved=%p facade=%p err=%v", resolved, manager, err)
	}
	storagePath := filepath.Join(basePath, "runtime", "storage")
	if _, statErr := os.Stat(storagePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("未调用 Disk 前不应提前创建磁盘根目录: %v", statErr)
	}
	localDisk, err := manager.Disk()
	if err != nil {
		t.Fatalf("解析默认磁盘失败: %v", err)
	}
	if err = localDisk.Write("reports/ready.txt", "ready"); err != nil {
		t.Fatalf("默认磁盘写入失败: %v", err)
	}
	if content, readErr := localDisk.Read("reports/ready.txt"); readErr != nil || content != "ready" {
		t.Fatalf("默认磁盘读取错误: content=%q err=%v", content, readErr)
	}
	publicDisk, err := manager.Disk("public")
	if err != nil {
		t.Fatalf("解析公共磁盘失败: %v", err)
	}
	if url, urlErr := publicDisk.URL("images/logo.png"); urlErr != nil || url != "/storage/images/logo.png" {
		t.Fatalf("公共磁盘 URL 错误: url=%q err=%v", url, urlErr)
	}
}

// TestAppThinkPHPPathsAndOverrides 验证 app、runtime、public、view 等路径
// 按 ThinkPHP 单应用规则解析相对值、绝对值和默认值。
func TestAppThinkPHPPathsAndOverrides(t *testing.T) {
	basePath := t.TempDir()
	app := NewAppUninitialized(basePath)
	t.Cleanup(func() { _ = app.Close() })

	if err := app.SetAppPath("domain"); err != nil {
		t.Fatalf("设置相对 app 路径失败: %v", err)
	}
	if app.GetAppPath() != filepath.Join(basePath, "domain") || app.ApplicationLangPath() != filepath.Join(basePath, "domain", "lang") {
		t.Fatalf("相对 app 路径解析错误: app=%q lang=%q", app.GetAppPath(), app.ApplicationLangPath())
	}
	if err := app.SetRuntimePath("var/runtime"); err != nil {
		t.Fatalf("设置相对 runtime 路径失败: %v", err)
	}
	expectedRuntime := filepath.Join(basePath, "var", "runtime")
	if app.GetRuntimePath() != expectedRuntime || app.RuntimeLogPath() != filepath.Join(expectedRuntime, "log") ||
		app.RuntimeCachePath() != filepath.Join(expectedRuntime, "cache") || app.RuntimeSessionPath() != filepath.Join(expectedRuntime, "session") {
		t.Fatalf("runtime 子目录错误: runtime=%q log=%q cache=%q session=%q", app.GetRuntimePath(), app.RuntimeLogPath(), app.RuntimeCachePath(), app.RuntimeSessionPath())
	}
	if app.ExceptionTemplatePath() != filepath.Join(basePath, "framework", "exception", "tpl") {
		t.Fatalf("异常模板目录错误: %q", app.ExceptionTemplatePath())
	}

	t.Setenv("APP_PUBLIC_PATH", "assets/public")
	if app.ProjectPublicPath() != filepath.Join(basePath, "assets", "public") {
		t.Fatalf("相对 APP_PUBLIC_PATH 错误: %q", app.ProjectPublicPath())
	}
	absolutePublic := filepath.Join(t.TempDir(), "public")
	t.Setenv("APP_PUBLIC_PATH", absolutePublic)
	if app.ProjectPublicPath() != absolutePublic {
		t.Fatalf("绝对 APP_PUBLIC_PATH 错误: %q", app.ProjectPublicPath())
	}
	t.Setenv("APP_PUBLIC_PATH", "")
	if err := app.config.Set("app.public_path", "web"); err != nil {
		t.Fatalf("设置 public_path 配置失败: %v", err)
	}
	if app.ProjectPublicPath() != filepath.Join(basePath, "web") {
		t.Fatalf("配置 public_path 错误: %q", app.ProjectPublicPath())
	}
	if err := app.config.Set("app.public_path", absolutePublic); err != nil {
		t.Fatalf("设置绝对 public_path 配置失败: %v", err)
	}
	if app.ProjectPublicPath() != absolutePublic {
		t.Fatalf("绝对配置 public_path 错误: %q", app.ProjectPublicPath())
	}

	for _, invalid := range []string{"", " leading", "trailing ", "bad\npath"} {
		if err := app.SetAppPath(invalid); err == nil {
			t.Errorf("非法 app 路径 %q 必须拒绝", invalid)
		}
		if err := app.SetRuntimePath(invalid); err == nil {
			t.Errorf("非法 runtime 路径 %q 必须拒绝", invalid)
		}
	}
	var nilApp *App
	if err := nilApp.SetAppPath("app"); err != ErrNilApplication {
		t.Fatalf("nil App.SetAppPath 错误: %v", err)
	}
	if err := nilApp.SetRuntimePath("runtime"); err != ErrNilApplication {
		t.Fatalf("nil App.SetRuntimePath 错误: %v", err)
	}
	if nilApp.GetRootPath() != "" || nilApp.GetAppPath() != "" || nilApp.ApplicationRuntimePath() != "" {
		t.Fatal("nil App 路径读取必须返回空字符串")
	}
}
