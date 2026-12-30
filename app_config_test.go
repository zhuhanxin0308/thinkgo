package framework

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/config"
	"github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/debug"
	"github.com/zhuhanxin0308/thinkgo/v3/env"
	"github.com/zhuhanxin0308/thinkgo/v3/metrics"
	"github.com/zhuhanxin0308/thinkgo/v3/middleware"
)

// TestInitializeOnlyLoadsRootConfigDirectory 验证单应用配置只来自根 config，
// app/config 不会作为多应用覆盖层被隐式读取。
func TestInitializeOnlyLoadsRootConfigDirectory(t *testing.T) {
	basePath := t.TempDir()
	rootConfigPath := filepath.Join(basePath, "config")
	applicationConfigPath := filepath.Join(basePath, "app", "config")
	for _, directory := range []string{rootConfigPath, applicationConfigPath} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatalf("创建配置目录失败: %v", err)
		}
	}
	if err := os.WriteFile(filepath.Join(rootConfigPath, "app.json"), []byte(`{"app_debug":false,"app_name":"root"}`), 0o600); err != nil {
		t.Fatalf("写入项目配置失败: %v", err)
	}
	requiredConfig := map[string]string{
		"cache.json":      `{"default":"file","stores":{"file":{"type":"File","path":"","prefix":"","expire":0,"tag_prefix":"tag:","serialize":[]}}}`,
		"filesystem.json": `{"default":"local","disks":{"local":{"type":"local","root":"./runtime/storage"}}}`,
		"log.json":        `{"default":"file","level":[],"type_channel":{},"close":false,"channels":{"file":{"type":"File","path":"","single":false,"apart_level":[],"max_files":0,"json":false,"close":false,"format":"[%s][%s] %s","realtime_write":false}}}`,
	}
	for name, content := range requiredConfig {
		if err := os.WriteFile(filepath.Join(rootConfigPath, name), []byte(content), 0o600); err != nil {
			t.Fatalf("写入必需配置 %s 失败: %v", name, err)
		}
	}
	if err := os.WriteFile(filepath.Join(applicationConfigPath, "app.json"), []byte(`{"app_debug":true,"app_name":"nested"}`), 0o600); err != nil {
		t.Fatalf("写入应用配置失败: %v", err)
	}

	app := NewConsoleAppUninitialized(basePath)
	if err := app.Initialize(); err != nil {
		t.Fatalf("初始化单应用失败: %v", err)
	}
	if app.config.GetBool("app.app_debug") {
		t.Fatal("app/config 不应覆盖根 config 的 app_debug")
	}
	if got := app.config.GetString("app.app_name"); got != "root" {
		t.Fatalf("单应用应保留根 config 值: got %q, want root", got)
	}
}

// TestReadConfigIntValueUsesStrictNonnegativeIntegerSemantics 验证连接池配置不截断小数或溢出整数。
func TestReadConfigIntValueUsesStrictNonnegativeIntegerSemantics(t *testing.T) {
	validCases := map[interface{}]int{
		int(0):             0,
		int(8):             8,
		int64(16):          16,
		float64(32):        32,
		json.Number("128"): 128,
		uint64(256):        256,
	}
	for raw, expected := range validCases {
		got, err := readConfigIntValue(raw)
		if err != nil || got != expected {
			t.Fatalf("合法整数 %#v 解析错误，期望 %d，实际 %d，错误 %v", raw, expected, got, err)
		}
	}
	invalidCases := []interface{}{
		-1,
		int64(-1),
		1.5,
		"64",
		true,
		json.Number("1.5"),
		uint64(math.MaxInt) + 1,
	}
	for _, raw := range invalidCases {
		if got, err := readConfigIntValue(raw); err == nil {
			t.Fatalf("非法连接池整数 %#v 应返回错误，实际值为 %d", raw, got)
		}
	}
}

const projectCaptureMarker = "THINKGO_CAPTURE_MARKER"

type projectCaptureSwitch struct{}

// UnmarshalJSON 在一次真实的环境覆盖过程中改变宿主状态，复现两个捕获时刻的差别。
func (*projectCaptureSwitch) UnmarshalJSON([]byte) error {
	return os.Setenv(projectCaptureMarker, "after")
}

func TestProjectEnvironmentCaptureIsSharedDuringInitialization(t *testing.T) {
	for _, childFirst := range []bool{false, true} {
		name := "入口应用"
		if childFirst {
			name = "子应用先初始化"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv(projectCaptureMarker, "before")
			t.Setenv("ZZ_CAPTURE_SWITCH", `[{}]`)
			base := t.TempDir()
			writeTestAppConfigFiles(t, base)
			owner := NewConsoleAppUninitialized(base)
			t.Cleanup(func() { _ = owner.Close() })
			if err := owner.Config().Set("thinkgo.capture_marker", "fallback"); err != nil {
				t.Fatal(err)
			}
			if err := owner.Config().Set("zz_capture_switch", []projectCaptureSwitch{}); err != nil {
				t.Fatal(err)
			}
			current := owner
			if childFirst {
				writeNativeApplicationConfig(t, base, "index", "website")
				if err := owner.RegisterApplications(func(*App) error { return nil }, ApplicationDefinition{Name: "index", Register: func(*App) error { return nil }}); err != nil {
					t.Fatal(err)
				}
				apps, err := owner.BuildApplications()
				if err != nil {
					t.Fatal(err)
				}
				current = apps["index"]
			}
			if err := current.Initialize(); err != nil {
				t.Fatal(err)
			}
			if os.Getenv(projectCaptureMarker) != "after" {
				t.Fatal("业务解码回调未修改宿主环境")
			}
			projectValue := current.ProjectConfig()["thinkgo"].(map[string]any)["capture_marker"]
			if current.Config().Get("thinkgo.capture_marker") != "before" || current.Env().Get(projectCaptureMarker) != "before" || projectValue != "before" {
				t.Fatalf("项目、当前配置与环境版本不一致: project=%v config=%v env=%v", projectValue, current.Config().Get("thinkgo.capture_marker"), current.Env().Get(projectCaptureMarker))
			}
		})
	}
}

// TestApplyProjectApplicationOverridesPublishesOneSharedBaseline 验证受信运行参数
// 同时覆盖入口工作副本、HTTP 项目快照以及尚未初始化的原生子应用基线。
func TestApplyProjectApplicationOverridesPublishesOneSharedBaseline(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	writeNativeApplicationConfig(t, basePath, "index", "website")
	writeNativeApplicationConfig(t, basePath, "admin", "backend")

	project := NewConsoleAppUninitialized(basePath)
	if err := project.RegisterApplications(
		func(*App) error { return nil },
		ApplicationDefinition{Name: "admin", Register: func(*App) error { return nil }},
		ApplicationDefinition{Name: "index", Register: func(*App) error { return nil }},
	); err != nil {
		t.Fatalf("注册项目配置覆盖测试应用失败: %v", err)
	}
	if err := project.Initialize(); err != nil {
		t.Fatalf("初始化项目配置覆盖测试应用失败: %v", err)
	}
	if err := project.BootProviders(); err != nil {
		t.Fatalf("启动项目配置覆盖测试应用失败: %v", err)
	}
	t.Cleanup(func() { _ = project.Close() })

	overrides := map[string]interface{}{
		"public_path": "custom-public",
		"server.host": "127.0.0.1",
		"server.port": 39091,
	}
	if err := project.ApplyProjectApplicationOverrides(overrides); err != nil {
		t.Fatalf("应用项目配置覆盖失败: %v", err)
	}
	if got := project.Config().GetString("app.server.host"); got != "127.0.0.1" {
		t.Fatalf("入口应用工作副本未更新: %q", got)
	}
	projectApplication := project.ProjectApplicationConfig()
	server, ok := projectApplication["server"].(map[string]interface{})
	if !ok || server["host"] != "127.0.0.1" || server["port"] != 39091 {
		t.Fatalf("项目 HTTP 快照未更新: %#v", projectApplication["server"])
	}

	applications, err := project.BuildApplications()
	if err != nil {
		t.Fatalf("构建覆盖后的原生应用失败: %v", err)
	}
	admin := applications["admin"]
	if admin == nil {
		t.Fatal("缺少 admin 原生应用")
	}
	if err := admin.Initialize(); err != nil {
		t.Fatalf("初始化覆盖后的 admin 应用失败: %v", err)
	}
	if got := admin.Config().GetString("app.server.host"); got != "127.0.0.1" {
		t.Fatalf("后初始化子应用未继承项目覆盖: %q", got)
	}
	if got := admin.Config().GetString("app.public_path"); got != "custom-public" {
		t.Fatalf("后初始化子应用未继承公共目录覆盖: %q", got)
	}
}

// TestApplyProjectApplicationOverridesRejectsInvalidOrRunningMutation 验证非法路径
// 不会发布部分配置，且运行租约建立后项目配置保持冻结。
func TestApplyProjectApplicationOverridesRejectsInvalidOrRunningMutation(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	app := mustBuildTestApp(t, basePath)
	t.Cleanup(func() { _ = app.Close() })

	hostBefore := app.Config().GetString("app.server.host")
	if err := app.ApplyProjectApplicationOverrides(map[string]interface{}{
		"server.host":      "127.0.0.1",
		" app.server.port": "39091",
	}); !errors.Is(err, ErrProjectConfigurationOverrideUnavailable) {
		t.Fatalf("非法相对路径应返回稳定错误: %v", err)
	}
	if got := app.Config().GetString("app.server.host"); got != hostBefore {
		t.Fatalf("非法批次不应发布部分配置: before=%q after=%q", hostBefore, got)
	}

	lease, err := app.AcquireRunLease()
	if err != nil {
		t.Fatalf("获取运行租约失败: %v", err)
	}
	defer lease.Release()
	if err := app.ApplyProjectApplicationOverrides(map[string]interface{}{
		"server.host": "127.0.0.1",
	}); !errors.Is(err, ErrProjectConfigurationOverrideUnavailable) || !errors.Is(err, ErrApplicationRunning) {
		t.Fatalf("运行期项目覆盖应被拒绝: %v", err)
	}
}

// TestApplicationRuntimeConfigAppliesAllApplicationFields 验证 app.json 的应用名称、环境和开关字段均落入运行时状态。
func TestApplicationRuntimeConfigAppliesAllApplicationFields(t *testing.T) {
	app := &App{
		BasePath:  t.TempDir(),
		AppName:   defaultApplicationDisplayName,
		config:    config.NewConfig(),
		container: NewContainer(),
		env:       env.NewEnv(),
		debug:     debug.NewDebug(),
		metrics:   metrics.NewRegistry(),
	}
	app.config.Set("app.app_name", "订单中心")
	app.config.Set("app.app_env", "staging")
	app.config.Set("app.app_debug", true)
	app.config.Set("app.metrics_enable", true)
	app.config.Set("app.session_enable", true)
	app.config.Set("app.csrf_enable", true)

	app.applyApplicationRuntimeConfig()

	if app.DisplayName() != "订单中心" || app.Environment() != "staging" {
		t.Fatalf("应用名称或环境未应用: name=%q environment=%q", app.DisplayName(), app.Environment())
	}
	if app.Location().String() != defaultTimezoneName || app.Now().Location().String() != defaultTimezoneName {
		t.Fatalf("应用时区未应用: location=%q now=%q", app.Location(), app.Now().Location())
	}
	if !app.DebugMode || !app.debug.Enabled || !app.metricsEnabled || !app.sessionEnabled || !app.csrfEnabled {
		t.Fatalf("应用开关未应用: debug=%t trace=%t metrics=%t session=%t csrf=%t", app.DebugMode, app.debug.Enabled, app.metricsEnabled, app.sessionEnabled, app.csrfEnabled)
	}
	if !app.metrics.Enabled() {
		t.Fatal("metrics_enable=true 应打开指标注册表")
	}
	if app.Get("app.name") != "订单中心" {
		t.Fatalf("应用名称未进入容器实例: %#v", app.Get("app.name"))
	}
}

// TestApplicationRuntimeDebugFollowsFinalConfigurationSnapshot 验证 Debug 状态
// 每次都由当前最终配置快照决定，历史 true 和仍然存在的环境变量都不能绕过快照。
func TestApplicationRuntimeDebugFollowsFinalConfigurationSnapshot(t *testing.T) {
	application := &App{
		config: config.NewConfig(),
		env:    env.NewEnv(),
		debug:  debug.NewDebug(),
	}
	if err := application.config.Set("app.app_debug", true); err != nil {
		t.Fatalf("写入初始 Debug 配置失败: %v", err)
	}
	application.applyApplicationRuntimeConfig()
	if !application.IsDebug() || !application.debug.Enabled {
		t.Fatal("最终配置中的 true 应开启应用与 Debug 服务")
	}

	t.Setenv("APP_DEBUG", "true")
	if err := application.config.Set("app.app_debug", false); err != nil {
		t.Fatalf("写入重载后的 Debug 配置失败: %v", err)
	}
	application.applyApplicationRuntimeConfig()
	if application.IsDebug() || application.debug.Enabled {
		t.Fatal("最终配置中的 false 必须关闭历史 Debug 状态，不能被旧环境来源重新开启")
	}
}

// TestApplicationRuntimeDebugHonorsExplicitAPICall 验证公开 Debug API 是
// 明确覆盖而不是一次易被后续配置重算抹掉的临时字段写入。
func TestApplicationRuntimeDebugHonorsExplicitAPICall(t *testing.T) {
	application := &App{
		config: config.NewConfig(),
		debug:  debug.NewDebug(),
	}
	if err := application.config.Set("app.app_debug", false); err != nil {
		t.Fatalf("写入关闭 Debug 的配置失败: %v", err)
	}
	application.Debug(true)
	application.applyApplicationRuntimeConfig()
	if !application.IsDebug() || !application.debug.Enabled {
		t.Fatal("Debug(true) 必须覆盖配置中的 false")
	}

	if err := application.config.Set("app.app_debug", true); err != nil {
		t.Fatalf("写入开启 Debug 的配置失败: %v", err)
	}
	application.Debug(false)
	application.applyApplicationRuntimeConfig()
	if application.IsDebug() || application.debug.Enabled {
		t.Fatal("Debug(false) 必须覆盖配置中的 true")
	}
}

// TestApplicationRuntimeAppliesThinkPHPTimezoneConfiguration 验证 app.default_timezone
// 与 ThinkPHP 一样改变当前应用的日期时间语义。
func TestApplicationRuntimeAppliesThinkPHPTimezoneConfiguration(t *testing.T) {
	app := &App{config: config.NewConfig()}
	app.config.Set("app.default_timezone", "America/New_York")
	app.applyApplicationRuntimeConfig()

	if app.Location().String() != "America/New_York" {
		t.Fatalf("default_timezone 未应用: got=%q", app.Location())
	}
	if startupErr := app.StartupError(); startupErr != nil {
		t.Fatalf("合法时区不应产生启动错误: %v", startupErr)
	}
}

// TestApplicationRuntimeConfigRejectsInvalidValues 验证应用字段非法时记录启动错误并使用安全默认值。
func TestApplicationRuntimeConfigRejectsInvalidValues(t *testing.T) {
	app := &App{config: config.NewConfig()}
	app.config.Set("app.app_name", "\r\n")
	app.config.Set("app.app_env", 123)
	app.config.Set("app.app_debug", "maybe")
	app.applyApplicationRuntimeConfig()

	startupErr := app.StartupError()
	if startupErr == nil || !strings.Contains(startupErr.Error(), "app.app_env") || !strings.Contains(startupErr.Error(), "app_debug") {
		t.Fatalf("非法应用字段应进入启动错误: %v", startupErr)
	}
	if app.DebugMode || app.Location() == nil || app.DisplayName() == "\r\n" {
		t.Fatalf("非法应用字段不应污染运行时默认值: debug=%t location=%v name=%q", app.DebugMode, app.Location(), app.DisplayName())
	}
	if app.Location().String() != defaultTimezoneName {
		t.Fatalf("非法配置后的默认时区必须为 %s: %v", defaultTimezoneName, app.Location())
	}
}

// TestApplicationRuntimeConfigAppliesOperationalAndDependencyPolicies 验证安全、数据库启动和运维访问策略进入不可变运行时状态。
func TestApplicationRuntimeConfigAppliesOperationalAndDependencyPolicies(t *testing.T) {
	app := &App{config: config.NewConfig()}
	app.config.Set("app.security_profile", string(SecurityProfileStatelessAPI))
	app.config.Set("app.database_startup_policy", string(DatabaseStartupRequired))
	app.config.Set("app.operational_routes_access", string(OperationalAccessRestricted))
	app.config.Set("app.operational_routes_allowed_cidrs", []interface{}{"127.0.0.0/8", "::1/128"})

	app.applyApplicationRuntimeConfig()

	if app.securityProfile != SecurityProfileStatelessAPI || app.databaseStartupPolicy != DatabaseStartupRequired {
		t.Fatalf("应用策略未应用: security=%q database=%q", app.securityProfile, app.databaseStartupPolicy)
	}
	if app.operationalAccess != OperationalAccessRestricted || len(app.operationalAllowedPrefixes) != 2 {
		t.Fatalf("运维访问策略未应用: access=%q prefixes=%v", app.operationalAccess, app.operationalAllowedPrefixes)
	}
	if startupErr := app.StartupError(); startupErr != nil {
		t.Fatalf("合法应用策略不应产生启动错误: %v", startupErr)
	}
}

// TestApplicationRuntimeConfigRejectsInvalidPolicies 验证未知策略和全网段运维白名单不能静默进入运行态。
func TestApplicationRuntimeConfigRejectsInvalidPolicies(t *testing.T) {
	app := &App{config: config.NewConfig()}
	app.config.Set("app.security_profile", "unknown")
	app.config.Set("app.database_startup_policy", "sometimes")
	app.config.Set("app.operational_routes_access", string(OperationalAccessRestricted))
	app.config.Set("app.operational_routes_allowed_cidrs", []interface{}{"0.0.0.0/0"})

	app.applyApplicationRuntimeConfig()

	startupErr := app.StartupError()
	if startupErr == nil || !strings.Contains(startupErr.Error(), "security_profile") ||
		!strings.Contains(startupErr.Error(), "database_startup_policy") ||
		!strings.Contains(startupErr.Error(), "operational_routes_allowed_cidrs") {
		t.Fatalf("非法应用策略应完整进入启动错误: %v", startupErr)
	}
}

// TestApplicationDatabaseTimezoneParametersRemainDeveloperControlled 验证框架不再
// 覆盖 ThinkPHP 允许开发者通过数据库配置指定的时区参数。
func TestApplicationDatabaseTimezoneParametersRemainDeveloperControlled(t *testing.T) {
	configuration, err := readDatabaseConfig(map[string]interface{}{
		"type": "mysql",
		"params": map[string]interface{}{
			"loc":       "Asia/Shanghai",
			"time_zone": "'+08:00'",
		},
	})
	if err != nil {
		t.Fatalf("读取数据库配置失败: %v", err)
	}
	applyDatabaseFallbacks(&configuration)
	if configuration.Params["loc"] != "Asia/Shanghai" || configuration.Params["time_zone"] != "'+08:00'" {
		t.Fatalf("数据库时区参数不应被框架改写: %#v", configuration.Params)
	}
}

// TestApplicationTimezoneDefaultsToThinkPHP 验证空应用使用 ThinkPHP 默认时区。
func TestApplicationTimezoneDefaultsToThinkPHP(t *testing.T) {
	var nilApp *App
	if nilApp.Location().String() != defaultTimezoneName {
		t.Fatalf("空应用时区必须回退 %s: %v", defaultTimezoneName, nilApp.Location())
	}
	app := &App{}
	if app.Location().String() != defaultTimezoneName || app.Now().Location().String() != defaultTimezoneName {
		t.Fatalf("未配置应用时区必须为 %s: location=%v now=%v", defaultTimezoneName, app.Location(), app.Now().Location())
	}
}

// TestConsoleConfigIsValidatedDuringApplicationInitialization 验证控制台危险路径不会等到命令执行时才被发现。
func TestConsoleConfigIsValidatedDuringApplicationInitialization(t *testing.T) {
	app := &App{BasePath: t.TempDir(), config: config.NewConfig()}
	app.config.Set("console.auto_path", "../outside")
	app.validateConsoleApplicationConfig()
	if startupErr := app.StartupError(); startupErr == nil || !strings.Contains(startupErr.Error(), "console.auto_path") {
		t.Fatalf("非法控制台输出目录应进入启动错误: %v", startupErr)
	}
}

// TestMiddlewareConfigAppliesAliasesAndPriorityTypes 验证 JSON 数组和代码配置数组都能驱动中间件别名与优先级。
func TestMiddlewareConfigAppliesAliasesAndPriorityTypes(t *testing.T) {
	app := &App{config: config.NewConfig(), middleware: middleware.NewPipeline()}
	base := middleware.Handler(func(req *context.Request, next func(*context.Request) *context.Response) *context.Response {
		return next(req)
	})
	app.middleware.Alias("base", base)
	app.config.Set("middleware.alias", map[string]interface{}{"public": "base"})
	app.config.Set("middleware.priority", []string{"public"})

	app.applyMiddlewareConfig()
	if app.middleware.ResolveAlias("public") == nil {
		t.Fatal("middleware.alias 未解析已注册别名")
	}
	if startupErr := app.StartupError(); startupErr != nil {
		t.Fatalf("合法中间件配置不应产生启动错误: %v", startupErr)
	}
}

func TestMiddlewareAliasReportsInvalidTargetTypeBeforeValue(t *testing.T) {
	for _, tc := range []struct {
		value interface{}
		want  string
	}{
		{true, `middleware.alias["public"] 必须是已注册别名字符串`},
		{12, `middleware.alias["public"] 必须是已注册别名字符串`},
		{nil, `middleware.alias["public"] 必须是已注册别名字符串`},
		{" ", "包含空别名或空目标"},
		{"unknown", "未注册或存在循环引用"},
	} {
		app := &App{config: config.NewConfig(), middleware: middleware.NewPipeline()}
		if err := app.config.Set("middleware.alias", map[string]interface{}{"public": tc.value}); err != nil {
			t.Fatal(err)
		}
		app.applyMiddlewareConfig()
		if err := app.StartupError(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("别名目标 %T 应报告 %q，实际为 %v", tc.value, tc.want, err)
		}
		if app.middleware.ResolveAlias("public") != nil {
			t.Fatal("非法目标不应注册别名")
		}
	}
}

// TestMiddlewareAliasesRejectNormalizedCollisions 验证冲突在发布任何别名前被确定地拒绝。
func TestMiddlewareAliasesRejectNormalizedCollisions(t *testing.T) {
	for _, target := range []string{"first", "second"} {
		t.Run(target, func(t *testing.T) {
			pipeline := middleware.NewPipeline()
			pipeline.Alias("first", func(request *context.Request, next func(*context.Request) *context.Response) *context.Response {
				return next(request)
			})
			pipeline.Alias("second", func(request *context.Request, next func(*context.Request) *context.Response) *context.Response {
				return next(request)
			})
			app := &App{config: config.NewConfig(), middleware: pipeline}
			if err := app.config.Set("middleware.alias", map[string]interface{}{
				"gate": "first", " gate ": target, "other": "second",
			}); err != nil {
				t.Fatal(err)
			}
			app.applyMiddlewareConfig()
			err := app.StartupError()
			if err == nil || !strings.Contains(err.Error(), "重复别名") || !strings.Contains(err.Error(), "gate") {
				t.Fatalf("规范化冲突必须产生明确启动错误: %v", err)
			}
			if pipeline.ResolveAlias("gate") != nil || pipeline.ResolveAlias("other") != nil {
				t.Fatal("冲突配置不得部分发布别名")
			}
			if pipeline.ResolveAlias("first") == nil || pipeline.ResolveAlias("second") == nil {
				t.Fatal("冲突不得破坏已注册处理器")
			}
		})
	}
}

// TestMiddlewareAliasesPreserveNormalizedChains 验证无歧义别名链与优先级继续使用规范名称。
func TestMiddlewareAliasesPreserveNormalizedChains(t *testing.T) {
	pipeline := middleware.NewPipeline()
	pipeline.Alias("base", func(request *context.Request, next func(*context.Request) *context.Response) *context.Response {
		return next(request)
	})
	app := &App{config: config.NewConfig(), middleware: pipeline}
	if err := app.config.Set("middleware", map[string]interface{}{
		"alias":    map[string]interface{}{" first ": " second ", " second ": "base"},
		"priority": []string{"first", "second"},
	}); err != nil {
		t.Fatal(err)
	}
	app.applyMiddlewareConfig()
	if err := app.StartupError(); err != nil {
		t.Fatal(err)
	}
	if pipeline.ResolveAlias("first") == nil || pipeline.ResolveAlias("second") == nil {
		t.Fatal("规范化别名链未完整发布")
	}
}
