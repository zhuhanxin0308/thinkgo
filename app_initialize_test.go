package framework

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/config"
	"github.com/zhuhanxin0308/thinkgo/v3/db"
	frameworkenv "github.com/zhuhanxin0308/thinkgo/v3/env"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/dotenvtest"
)

type perRequestTestController struct {
	marker int
}

// initTestConnection 用最小连接实现隔离初始化测试，避免依赖真实数据库驱动。
type initTestConnection struct {
	identity db.ConnectionID
}

func (c *initTestConnection) ConnectionID() db.ConnectionID {
	return c.identity
}

func (c *initTestConnection) Select(context.Context, db.SelectRequest) ([]map[string]interface{}, error) {
	return nil, nil
}

func (c *initTestConnection) Insert(context.Context, db.InsertRequest) (db.InsertResult, error) {
	return db.InsertResult{Affected: 1}, nil
}

func (c *initTestConnection) Update(context.Context, db.UpdateRequest) (db.UpdateResult, error) {
	return db.UpdateResult{Affected: 1}, nil
}

func (c *initTestConnection) Delete(context.Context, db.DeleteRequest) (db.DeleteResult, error) {
	return db.DeleteResult{Deleted: 1}, nil
}

func (c *initTestConnection) Count(context.Context, db.CountRequest) (int64, error) {
	return 0, nil
}

func (c *initTestConnection) Close() error {
	return nil
}

// initTestConnector 记录应用初始化时传入连接器的配置，验证数据库配置是否被正确加载。
type initTestConnector struct {
	lock   sync.Mutex
	config db.Config
	called bool
}

var (
	appInitConnectorOnce sync.Once
	appInitConnectorErr  error
)

const appInitConnectorName = "__app_init_test_connector__"

func (c *initTestConnector) Connect(config db.Config) (db.Connection, error) {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.config = config
	c.called = true
	return &initTestConnection{identity: db.NewConnectionID("app-init-test")}, nil
}

func (c *initTestConnector) LastConfig() (db.Config, bool) {
	c.lock.Lock()
	defer c.lock.Unlock()
	return c.config, c.called
}

// writeTestAppConfigFiles 写入初始化框架所需的最小配置文件。
func writeTestAppConfigFiles(t *testing.T, basePath string) {
	t.Helper()
	appInitConnectorOnce.Do(func() {
		appInitConnectorErr = db.RegisterConnector(appInitConnectorName, &initTestConnector{})
	})
	if appInitConnectorErr != nil {
		t.Fatalf("注册应用初始化测试连接器失败: %v", appInitConnectorErr)
	}

	configDir := filepath.Join(basePath, "config")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatalf("创建测试配置目录失败: %v", err)
	}

	files := map[string]string{
		"app.json": `{
  "app_env": "test",
  "app_debug": false,
  "app_trace": false,
  "csrf_enable": false,
  "default_lang": "zh-cn",
  "session_enable": false,
  "server": {
    "host": "127.0.0.1",
    "port": 8080,
    "read_header_timeout_ms": 1000,
    "read_timeout_ms": 2000,
    "write_timeout_ms": 2000,
    "idle_timeout_ms": 3000,
    "shutdown_timeout_ms": 1000,
    "max_header_bytes": 1048576,
    "max_body_bytes": 1048576,
    "multipart_max_memory_mb": 8
  },
  "compression": {
    "enable": false
  }
}`,
		"log.json": `{
  "default": "file",
  "channels": {
    "file": {
      "type": "file",
      "path": "` + filepath.ToSlash(filepath.Join(basePath, "runtime", "log")) + `"
    }
  }
}`,
		"cache.json": `{
  "default": "file",
  "stores": {
    "file": {
      "type": "file",
      "path": "` + filepath.ToSlash(filepath.Join(basePath, "runtime", "cache")) + `"
    }
  }
}`,
		"view.json": `{
  "view_path": "app/view",
  "view_suffix": "html",
  "cache": true
}`,
		"cookie.json": `{"secret":""}`,
		"csrf.json":   `{"secret":""}`,
		"session.json": `{
  "type": "memory",
  "name": "TESTSESSID",
  "expire": 600
}`,
		"database.json": `{
  "default": "` + appInitConnectorName + `",
  "connections": {
    "` + appInitConnectorName + `": {
      "type": "` + appInitConnectorName + `",
      "database": "test"
    }
  }
}`,
	}

	for name, content := range files {
		if err := os.WriteFile(filepath.Join(configDir, name), []byte(content), 0o644); err != nil {
			t.Fatalf("写入测试配置 %s 失败: %v", name, err)
		}
	}
}

// TestInitializeAppliesUnifiedEnvironmentConfig 验证环境层按完整配置路径统一覆盖应用与 Provider 配置。
func TestInitializeAppliesUnifiedEnvironmentConfig(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	overriddenCachePath := filepath.ToSlash(filepath.Join(basePath, "runtime", "environment-cache"))
	environmentContent := strings.Join([]string{
		"[APP]",
		"APP_DEBUG = true",
		"SERVER_PORT = 19090",
		"",
		"[CACHE]",
		"STORES_FILE_PATH = " + overriddenCachePath,
	}, "\n")
	if err := dotenvtest.WriteFile(filepath.Join(basePath, ".env"), []byte(environmentContent)); err != nil {
		t.Fatalf("写入统一环境配置失败: %v", err)
	}

	app := mustBuildTestApp(t, basePath)
	t.Cleanup(func() { _ = app.Close() })

	if !app.DebugMode {
		t.Fatal("APP_APP_DEBUG 未覆盖 app.app_debug")
	}
	if got := app.config.GetInt("app.server.port"); got != 19090 {
		t.Fatalf("APP_SERVER_PORT 未覆盖 app.server.port，实际为 %d", got)
	}
	if got := filepath.Clean(app.config.GetString("cache.stores.file.path")); got != filepath.Clean(overriddenCachePath) {
		t.Fatalf("CACHE_STORES_FILE_PATH 未覆盖缓存目录，实际为 %q", got)
	}
	if _, err := os.Stat(overriddenCachePath); err != nil {
		t.Fatalf("文件缓存 Provider 未使用环境层覆盖后的目录: %v", err)
	}
}

// TestEnvironmentExampleMatchesDeclaredConfigStructure 验证环境模板中的每个值都能按配置默认类型完成合并。
func TestEnvironmentExampleMatchesDeclaredConfigStructure(t *testing.T) {
	t.Setenv("APP_SERVER_HOST", "127.0.0.1")
	t.Setenv("APP_SERVER_PORT", "39091")
	t.Setenv("APP_PUBLIC_PATH", "web")
	configuration := config.NewConfig()
	if err := configuration.LoadAll(filepath.Join("testdata", "project", "config")); err != nil {
		t.Fatalf("加载项目配置结构失败: %v", err)
	}
	environment := frameworkenv.NewEnv()
	// Git 中的公开模板为 0644；实际环境文件必须以 0600 落盘后才能通过安全校验。
	example, err := os.ReadFile(filepath.Join("testdata", "project", ".env.example"))
	if err != nil {
		t.Fatalf("读取环境变量模板失败: %v", err)
	}
	environmentPath := filepath.Join(t.TempDir(), ".env")
	if err := dotenvtest.WriteFile(environmentPath, example); err != nil {
		t.Fatalf("创建隔离环境文件失败: %v", err)
	}
	if err := environment.Load(environmentPath); err != nil {
		t.Fatalf("加载环境变量模板失败: %v", err)
	}
	if err := configuration.ApplyEnvironment(environment); err != nil {
		t.Fatalf("环境变量模板与配置结构不兼容: %v", err)
	}
	if host := configuration.GetString("app.server.host"); host != "127.0.0.1" {
		t.Fatalf("APP_SERVER_HOST 未覆盖声明的监听地址: %q", host)
	}
	if port := configuration.GetInt("app.server.port"); port != 39091 {
		t.Fatalf("APP_SERVER_PORT 未按整数类型覆盖声明端口: %d", port)
	}
	if publicPath := configuration.GetString("app.public_path"); publicPath != "web" {
		t.Fatalf("APP_PUBLIC_PATH 未覆盖声明的公共目录: %q", publicPath)
	}
	if !configuration.GetBool("app.app_debug") {
		t.Fatal(".env.example 顶层 APP_DEBUG=true 应回退覆盖声明的 app.app_debug")
	}
	if envName := configuration.GetString("app.app_env"); envName != "development" {
		t.Fatalf("testdata/project/config/app.json 应声明默认 app_env 示例，实际为 %q", envName)
	}
}

// TestInitializeBuildsStrictCookieSessionAndCSRFServices 验证安全模块配置、路径和容器绑定统一生效。
func TestInitializeBuildsStrictCookieSessionAndCSRFServices(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	secret := strings.Repeat("s", 32)
	cookieConfig := `{
  "prefix": "think_",
  "secret": "` + secret + `",
  "path": "/",
  "httponly": true,
  "samesite": "Lax",
  "sign_max_age": 3600
}`
	sessionConfig := `{
  "name": "SID",
  "type": "file",
  "storage_path": "./runtime/session",
  "cookie_path": "/account",
  "expire": 600,
  "httponly": true,
  "samesite": "Strict",
  "max_data_bytes": 32768
}`
	csrfConfig := `{
  "cookie_name": "csrf_token",
  "header_name": "X-CSRF-Token",
  "field_name": "_csrf",
  "cookie_path": "/",
  "secure": false,
  "samesite": "Lax",
  "max_age": 600,
  "secret": "",
  "safe_methods": ["GET", "HEAD", "OPTIONS"]
}`
	for name, content := range map[string]string{
		"cookie.json": cookieConfig, "session.json": sessionConfig, "csrf.json": csrfConfig,
	} {
		if err := os.WriteFile(filepath.Join(basePath, "config", name), []byte(content), 0o600); err != nil {
			t.Fatalf("写入安全模块测试配置 %s 失败: %v", name, err)
		}
	}
	app := mustBuildTestConsoleApp(t, basePath)
	t.Cleanup(func() { _ = app.Close() })
	if err := app.StartupError(); err != nil {
		t.Fatalf("合法安全模块配置不应产生启动错误: %v", err)
	}
	if app.cookie == nil || app.session == nil || app.middleware.ResolveAlias("csrf") == nil {
		t.Fatal("Cookie、Session 与 CSRF 服务必须全部初始化")
	}
	if app.Get("cookie") != app.cookie || app.Get("session") != app.session {
		t.Fatal("Cookie 与 Session 必须绑定到应用容器")
	}
	expectedStorage := filepath.Clean(filepath.Join(basePath, "runtime", "session"))
	if app.session.GetConfig().StoragePath != expectedStorage {
		t.Fatalf("Session 相对路径未基于应用根目录解析: %q", app.session.GetConfig().StoragePath)
	}
	if _, err := os.Stat(expectedStorage); err != nil {
		t.Fatalf("Session 存储目录未创建: %v", err)
	}
}

// TestInitializeReportsInvalidSecurityModuleConfiguration 验证安全配置错误不会被隐式默认值掩盖。
func TestInitializeReportsInvalidSecurityModuleConfiguration(t *testing.T) {
	tests := []struct {
		name       string
		filename   string
		content    string
		errorMatch string
	}{
		{name: "Cookie 未知字段", filename: "cookie.json", content: `{"unexpected":true}`, errorMatch: "初始化 Cookie 失败"},
		{name: "Session 废弃 path 字段", filename: "session.json", content: `{"type":"memory","path":"./runtime/session"}`, errorMatch: "初始化 Session 失败"},
		{name: "Session 相对路径越界", filename: "session.json", content: `{"type":"file","storage_path":"../outside"}`, errorMatch: "初始化 Session 失败"},
		{name: "CSRF 把 POST 设为安全方法", filename: "csrf.json", content: `{"safe_methods":["GET","POST"]}`, errorMatch: "初始化 CSRF 失败"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			basePath := t.TempDir()
			writeTestAppConfigFiles(t, basePath)
			if err := os.WriteFile(filepath.Join(basePath, "config", test.filename), []byte(test.content), 0o600); err != nil {
				t.Fatalf("写入非法安全配置失败: %v", err)
			}
			app, _ := initializeTestConsoleApp(t, basePath)
			if err := app.StartupError(); err == nil || !strings.Contains(err.Error(), test.errorMatch) {
				t.Fatalf("非法配置应进入启动错误并包含 %q，实际为 %v", test.errorMatch, err)
			}
			if app.cookie == nil || app.session == nil || app.middleware.ResolveAlias("csrf") == nil {
				t.Fatal("启动错误后安全服务仍必须保持非空且可拒绝请求")
			}
		})
	}
}

// TestInitializeReportsEnvironmentLoadError 验证损坏的 .env 不会被初始化流程静默忽略。
func TestInitializeReportsEnvironmentLoadError(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	if err := dotenvtest.WriteFile(filepath.Join(basePath, ".env"), []byte("INVALID LINE")); err != nil {
		t.Fatalf("写入损坏环境文件失败: %v", err)
	}

	app, _ := initializeTestConsoleApp(t, basePath)
	if err := app.StartupError(); err == nil || !strings.Contains(err.Error(), "load environment failed") {
		t.Fatalf("损坏 .env 应进入启动错误，实际为 %v", err)
	}
}

// TestInitializeRejectsInvalidBooleanEnvironmentOverride 验证非法布尔环境变量不会被静默解释为 false。
func TestInitializeRejectsInvalidBooleanEnvironmentOverride(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	t.Setenv("APP_APP_DEBUG", "not-a-boolean")

	app, _ := initializeTestConsoleApp(t, basePath)
	if err := app.StartupError(); err == nil || !strings.Contains(err.Error(), "APP_APP_DEBUG") {
		t.Fatalf("非法 APP_APP_DEBUG 应进入启动错误，实际为 %v", err)
	}
}

// TestInitializeAppliesSecurityEnvironmentOverrides 验证生产部署可通过环境变量注入安全配置。
func TestInitializeAppliesSecurityEnvironmentOverrides(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	cookieSecret := strings.Repeat("c", 32)
	csrfSecret := strings.Repeat("s", 32)
	t.Setenv("COOKIE_SECRET", cookieSecret)
	t.Setenv("CSRF_SECRET", csrfSecret)
	t.Setenv("APP_CSRF_ENABLE", "true")

	app := mustBuildTestConsoleApp(t, basePath)
	t.Cleanup(func() { _ = app.Close() })
	if err := app.StartupError(); err != nil {
		t.Fatalf("合法安全环境变量不应产生启动错误: %v", err)
	}
	if app.cookie == nil {
		t.Fatal("Cookie 服务必须完成初始化")
	}
	if got := app.cookie.GetConfig().Secret; got != cookieSecret {
		t.Fatalf("COOKIE_SECRET 未覆盖 Cookie 配置，实际为 %q", got)
	}
	if got := app.config.GetString("csrf.secret"); got != csrfSecret {
		t.Fatalf("CSRF_SECRET 未覆盖 CSRF 配置，实际为 %q", got)
	}
	if !app.config.GetBool("app.csrf_enable", false) {
		t.Fatal("APP_CSRF_ENABLE=true 应启用全局 CSRF")
	}
}

// TestInitializeRejectsInvalidCSRFEnvironmentOverride 验证非法 CSRF 开关不会被静默解释为 false。
func TestInitializeRejectsInvalidCSRFEnvironmentOverride(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	t.Setenv("APP_CSRF_ENABLE", "not-a-boolean")

	app, _ := initializeTestConsoleApp(t, basePath)
	if err := app.StartupError(); err == nil || !strings.Contains(err.Error(), "APP_CSRF_ENABLE") {
		t.Fatalf("非法 APP_CSRF_ENABLE 应进入启动错误，实际为 %v", err)
	}
}

// TestEnvironmentUsesUnifiedEnvironmentPrecedence 验证 Environment 同样遵循进程变量优先、.env 兜底。
func TestEnvironmentUsesUnifiedEnvironmentPrecedence(t *testing.T) {
	previous, existed := os.LookupEnv("APP_APP_ENV")
	if err := os.Unsetenv("APP_APP_ENV"); err != nil {
		t.Fatalf("清理 APP_APP_ENV 失败: %v", err)
	}
	t.Cleanup(func() {
		if existed {
			_ = os.Setenv("APP_APP_ENV", previous)
		} else {
			_ = os.Unsetenv("APP_APP_ENV")
		}
	})

	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	if err := dotenvtest.WriteFile(filepath.Join(basePath, ".env"), []byte("[APP]\nAPP_ENV=staging\n")); err != nil {
		t.Fatalf("写入环境文件失败: %v", err)
	}
	app := mustBuildTestConsoleApp(t, basePath)
	t.Cleanup(func() { _ = app.Close() })
	if got := app.Environment(); got != "staging" {
		t.Fatalf("Environment 应读取 .env 兜底，实际为 %q", got)
	}
}

// TestInitializeIsIdempotent 验证重复初始化不会替换资源或叠加后台任务和中间件。
func TestInitializeIsIdempotent(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	app := mustBuildTestConsoleApp(t, basePath)
	t.Cleanup(func() { _ = app.Close() })

	manager := app.dbManager
	logger := app.log
	pipeline := app.middleware
	if err := app.Initialize(); err != nil {
		t.Fatalf("重复初始化应返回首次结果，实际为 %v", err)
	}
	if app.dbManager != manager || app.log != logger || app.middleware != pipeline {
		t.Fatal("重复 Initialize 不应替换已初始化资源")
	}
}

// TestInitializeIncompleteApplicationReturnsStableStartupError 验证不完整应用返回可诊断且稳定的启动错误。
func TestInitializeIncompleteApplicationReturnsStableStartupError(t *testing.T) {
	app := &App{}
	firstErr := app.Initialize()
	if firstErr == nil || errors.Is(firstErr, ErrApplicationInitializationPanic) {
		t.Fatalf("不完整应用应返回普通初始化错误而非依赖 panic，实际为 %v", firstErr)
	}
	if err := app.Initialize(); err == nil || err.Error() != firstErr.Error() {
		t.Fatalf("重复 Initialize 应返回首次初始化结果，首次为 %v，实际为 %v", firstErr, err)
	}
}

// TestInitializeReportsLanguageLoadError 验证应用初始化不会吞掉语言包加载错误。
func TestInitializeReportsLanguageLoadError(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	langDir := filepath.Join(basePath, "app", "lang")
	if err := os.MkdirAll(langDir, 0o755); err != nil {
		t.Fatalf("创建语言目录失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(langDir, "zh-cn.json"), []byte(`{"auth":`), 0o644); err != nil {
		t.Fatalf("写入损坏语言包失败: %v", err)
	}

	app, _ := initializeTestApp(t, basePath)

	err := app.StartupError()
	if err == nil {
		t.Fatal("损坏语言包应记录启动错误")
	}
	if !strings.Contains(err.Error(), "加载语言文件失败") {
		t.Fatalf("启动错误应指向语言包加载失败，实际为 %v", err)
	}
}

// TestInitializeWithNilLangSnapshot 验证启动填充语言默认值时保留原有 nil 配置。
func TestInitializeWithNilLangSnapshot(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	app := NewAppUninitialized(basePath)
	t.Cleanup(func() { _ = app.Close() })
	if err := app.Config().Set("lang", map[string]interface{}(nil)); err != nil {
		t.Fatal(err)
	}
	if err := app.Initialize(); err != nil {
		t.Fatal(err)
	}
	if !app.Config().Has("lang") || app.Config().GetMap("lang") != nil {
		t.Fatal("语言服务初始化应保留 nil 配置快照")
	}
	if got := app.Lang().GetDefaultLang(); got != app.Config().GetString("app.default_lang") {
		t.Fatalf("语言服务未继承应用默认语言: %q", got)
	}
}

// TestInitializeReportsInvalidLanguageConfig 验证非法多语言配置会阻止应用静默使用默认值启动。
func TestInitializeReportsInvalidLanguageConfig(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	configFile := filepath.Join(basePath, "config", "lang.json")
	if err := os.WriteFile(configFile, []byte(`{"default_lang":"zh-cn","unknown":true}`), 0o644); err != nil {
		t.Fatalf("写入非法多语言配置失败: %v", err)
	}

	app, _ := initializeTestConsoleApp(t, basePath)
	if err := app.StartupError(); err == nil || !strings.Contains(err.Error(), "初始化多语言配置失败") {
		t.Fatalf("非法多语言配置应进入启动错误，实际为 %v", err)
	}
}

// TestInitializeBindsControllersAsFactory 验证初始化后控制器应按请求新建，而不是被容器缓存成单例。
func TestInitializeBindsControllersAsFactory(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)

	const controllerName = "__test_per_request_controller__"
	app := NewAppUninitialized(basePath)
	if err := app.RegisterController(controllerName, &perRequestTestController{}); err != nil {
		t.Fatalf("注册测试控制器失败: %v", err)
	}
	if err := app.Initialize(); err != nil {
		t.Fatalf("初始化显式注册控制器的应用失败: %v", err)
	}
	defer func() {
		if err := app.Close(); err != nil {
			t.Errorf("关闭控制器工厂测试应用失败: %v", err)
		}
	}()

	first, err := app.Make(controllerName)
	if err != nil {
		t.Fatalf("第一次解析控制器失败: %v", err)
	}
	second, err := app.Make(controllerName)
	if err != nil {
		t.Fatalf("第二次解析控制器失败: %v", err)
	}

	firstController, firstOK := first.(*perRequestTestController)
	secondController, secondOK := second.(*perRequestTestController)
	if !firstOK || !secondOK {
		t.Fatalf("控制器解析类型错误: first=%T second=%T", first, second)
	}
	firstController.marker = 1
	if firstController == secondController || secondController.marker != 0 {
		t.Fatal("控制器应为每次请求创建新实例，不应被容器缓存")
	}
}

// TestInitializeLoadsUnixTimestampValueType 验证应用初始化会把数据库配置中的 Unix 时间戳模式传给连接器，
// 避免运行时仍回退到 datetime 模式而导致 int 时间字段更新失败。
func TestInitializeLoadsUnixTimestampValueType(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	setDatabaseStartupPolicyForTest(t, basePath, DatabaseStartupRequired)

	connectorName := fmt.Sprintf("__test_init_timestamp_connector_%d__", time.Now().UnixNano())
	connector := &initTestConnector{}
	if err := db.RegisterConnector(connectorName, connector); err != nil {
		t.Fatalf("注册测试连接器失败: %v", err)
	}

	databaseConfig := fmt.Sprintf(`{
  "default": %q,
  "connections": {
    %q: {
      "type": %q,
      "database": "ignored",
      "auto_timestamp": true,
      "create_time_field": "create_time",
      "update_time_field": "update_time",
      "timestamp_value_type": "unix"
    }
  }
}`, connectorName, connectorName, connectorName)
	if err := os.WriteFile(filepath.Join(basePath, "config", "database.json"), []byte(databaseConfig), 0o644); err != nil {
		t.Fatalf("覆盖数据库配置失败: %v", err)
	}

	app := mustBuildTestApp(t, basePath)
	defer func() {
		if app.log != nil {
			_ = app.log.Close()
		}
		if app.db != nil {
			_ = app.db.Close()
		}
	}()

	if app.db == nil {
		t.Fatal("应用初始化后默认数据库连接不应为空")
	}
	if app.db.Location().String() != defaultTimezoneName {
		t.Fatalf("数据库未继承应用时区: got=%q", app.db.Location())
	}

	config, ok := connector.LastConfig()
	if !ok {
		t.Fatal("初始化阶段应调用测试连接器")
	}
	if config.TimestampValueType != db.TimestampValueTypeUnix {
		t.Fatalf("初始化后传给连接器的时间戳模式错误，实际为 %q", config.TimestampValueType)
	}
	if !config.AutoTimestamp {
		t.Fatal("初始化后应保留 auto_timestamp 配置")
	}
	if config.CreateTimeField != "create_time" || config.UpdateTimeField != "update_time" {
		t.Fatalf("初始化后时间字段配置错误，实际 create=%q update=%q", config.CreateTimeField, config.UpdateTimeField)
	}
}
