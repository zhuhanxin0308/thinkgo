package deploy

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/config"
)

func newDeployTestApp(t *testing.T) (*framework.App, *config.Config) {
	t.Helper()
	basePath := t.TempDir()
	app := framework.NewAppUninitialized(basePath)
	t.Cleanup(func() { _ = app.Close() })
	configuration, err := framework.ResolveServiceAs[*config.Config](app, framework.ServiceConfig)
	if err != nil {
		t.Fatalf("解析部署测试配置失败: %v", err)
	}
	return app, configuration
}

// TestAuditorSortsChecksAndIsolatesPanic 验证部署检查顺序稳定，单个 panic 不会跳过其它检查。
func TestAuditorSortsChecksAndIsolatesPanic(t *testing.T) {
	auditor, err := NewAuditor(
		checkFunc{name: "z.pass", run: func(context.Context, *framework.App) Result { return pass("ok") }},
		checkFunc{name: "a.panic", run: func(context.Context, *framework.App) Result { panic("broken") }},
	)
	if err != nil {
		t.Fatalf("创建部署审计器失败: %v", err)
	}
	report := auditor.Run(context.Background(), nil)
	if len(report.Results) != 2 || report.Results[0].Name != "a.panic" || report.Results[1].Name != "z.pass" {
		t.Fatalf("部署检查顺序错误: %#v", report.Results)
	}
	if report.Results[0].Level != LevelFail || report.Results[1].Level != LevelPass || !report.Failed(false) {
		t.Fatalf("部署检查 panic 隔离错误: %#v", report.Results)
	}
	if _, err := NewAuditor(
		checkFunc{name: "duplicate", run: func(context.Context, *framework.App) Result { return pass("ok") }},
		checkFunc{name: "duplicate", run: func(context.Context, *framework.App) Result { return pass("ok") }},
	); err == nil {
		t.Fatal("重复部署检查名称必须被拒绝")
	}
}

// TestAuditorBoundsContextIgnoringChecks 验证忽略 context 的扩展检查不能阻塞审计，
// 且重复超时不会创建无限后台 goroutine。
func TestAuditorBoundsContextIgnoringChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stop := make(chan struct{})
		defer close(stop)
		auditor, err := NewAuditor(checkFunc{name: "blocking", run: func(context.Context, *framework.App) Result {
			<-stop
			return pass("released")
		}})
		if err != nil {
			t.Fatalf("创建阻塞检查审计器失败: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		started := time.Now()
		report := auditor.Run(ctx, nil)
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Fatalf("忽略 context 的检查仍阻塞审计: elapsed=%s", elapsed)
		}
		if len(report.Results) != 1 || report.Results[0].Level != LevelFail || !strings.Contains(report.Results[0].Message, "超时") {
			t.Fatalf("阻塞检查必须返回稳定超时失败: %#v", report.Results)
		}

		for index := 0; index < maximumOrphanedChecks-1; index++ {
			shortCtx, shortCancel := context.WithTimeout(context.Background(), time.Millisecond)
			if result := auditor.Run(shortCtx, nil).Results[0]; result.Level != LevelFail {
				t.Fatalf("第 %d 次超时检查必须失败: %#v", index, result)
			}
			shortCancel()
		}
		shortCtx, shortCancel := context.WithTimeout(context.Background(), time.Second)
		defer shortCancel()
		result := auditor.Run(shortCtx, nil).Results[0]
		if result.Level != LevelBusy || !strings.Contains(result.Message, "槽") {
			t.Fatalf("孤儿检查达到上限后必须 fail-closed: %#v", result)
		}
	})
}

// TestProductionAndHostChecksRejectUnsafeConfiguration 验证非生产、调试开关和通配 Host 都会阻断部署。
func TestProductionAndHostChecksRejectUnsafeConfiguration(t *testing.T) {
	app, configuration := newDeployTestApp(t)
	configuration.Set("app.app_env", "development")
	configuration.Set("app.app_debug", true)
	configuration.Set("app.server.allowed_hosts", []interface{}{"*"})
	if result := checkProductionConfiguration(context.Background(), app); result.Level != LevelFail {
		t.Fatalf("开发环境必须阻断部署: %#v", result)
	}
	if result := checkAllowedHosts(context.Background(), app); result.Level != LevelFail {
		t.Fatalf("通配 Host 必须阻断部署: %#v", result)
	}

	for _, envName := range []string{"production", "prod", " release "} {
		configuration.Set("app.app_env", envName)
		configuration.Set("app.app_debug", false)
		configuration.Set("app.app_trace", false)
		configuration.Set("app.security_profile", string(framework.SecurityProfileStatelessAPI))
		configuration.Set("app.server.allowed_hosts", []interface{}{"api.example.com"})
		if result := checkProductionConfiguration(context.Background(), app); result.Level != LevelPass {
			t.Fatalf("安全生产配置 (%q) 应通过: %#v", envName, result)
		}
	}
	if result := checkAllowedHosts(context.Background(), app); result.Level != LevelPass {
		t.Fatalf("显式 Host 应通过: %#v", result)
	}
}

// TestSecurityHeaderCheckRequiresExplicitProductionPolicy 验证浏览器安全响应头
// 必须显式启用；普通审计给出警告，严格发布门禁会据此阻断。
func TestSecurityHeaderCheckRequiresExplicitProductionPolicy(t *testing.T) {
	app, configuration := newDeployTestApp(t)
	if result := checkSecurityHeaders(context.Background(), app); result.Level != LevelWarn {
		t.Fatalf("未启用安全响应头必须产生警告: %#v", result)
	}
	configuration.Set("security_headers.baseline", true)
	if result := checkSecurityHeaders(context.Background(), app); result.Level != LevelWarn || !strings.Contains(result.Message, "基础") {
		t.Fatalf("基础响应头不得冒充完整策略: %#v", result)
	}
	configuration.Set("security_headers.enable", true)
	if result := checkSecurityHeaders(context.Background(), app); result.Level != LevelPass {
		t.Fatalf("显式启用安全响应头应通过: %#v", result)
	}
}

// TestRuntimeAndTLSChecksUseRealFilesystemState 验证运行时写入探针会清理，伪造的 TLS 文本不能通过门禁。
func TestRuntimeAndTLSChecksUseRealFilesystemState(t *testing.T) {
	app, configuration := newDeployTestApp(t)
	if err := os.MkdirAll(app.RuntimePath, 0o700); err != nil {
		t.Fatalf("创建部署测试运行时目录失败: %v", err)
	}
	if result := checkRuntimeFilesystem(context.Background(), app); result.Level != LevelPass {
		t.Fatalf("可写运行时目录应通过: %#v", result)
	}
	entries, err := os.ReadDir(app.RuntimePath)
	if err != nil || len(entries) != 0 {
		t.Fatalf("运行时写入探针必须清理: entries=%v err=%v", entries, err)
	}

	certPath := filepath.Join(app.BasePath, "cert.pem")
	keyPath := filepath.Join(app.BasePath, "key.pem")
	if err := os.WriteFile(certPath, []byte("certificate"), 0o644); err != nil {
		t.Fatalf("写入测试证书失败: %v", err)
	}
	if err := os.WriteFile(keyPath, []byte("private-key"), 0o600); err != nil {
		t.Fatalf("写入测试私钥失败: %v", err)
	}
	configuration.Set("app.server.tls.enable", true)
	configuration.Set("app.server.tls.cert_file", certPath)
	configuration.Set("app.server.tls.key_file", keyPath)
	result := checkTLSFiles(context.Background(), app)
	if result.Level != LevelFail {
		t.Fatalf("非 PEM 文本必须被 TLS 门禁拒绝: %#v", result)
	}
	if strings.Contains(result.Message, certPath) || strings.Contains(result.Message, keyPath) || strings.Contains(result.Message, "private-key") {
		t.Fatalf("TLS 门禁错误不得泄露路径或私钥内容: %#v", result)
	}
}

// TestRouteCheckLoadsRegisteredRoutes 验证部署审计会执行正式路由加载器，
// 不能把尚未触发首次请求的动态路由误报为纯静态应用。
func TestRouteCheckLoadsRegisteredRoutes(t *testing.T) {
	app, _ := newDeployTestApp(t)
	if err := app.RegisterRouteLoader(func(current *framework.App) error {
		current.Route().Get("/health", func() string { return "ok" })
		return nil
	}); err != nil {
		t.Fatalf("注册部署审计路由失败: %v", err)
	}
	result := checkRoutes(context.Background(), app)
	if result.Level != LevelPass || !strings.Contains(result.Message, "1 条") {
		t.Fatalf("部署审计未加载注册路由: %#v", result)
	}
}

// TestDefaultAuditorExposesStableCoverage 验证默认检查集合完整且严格模式会阻断警告。
func TestDefaultAuditorExposesStableCoverage(t *testing.T) {
	app, _ := newDeployTestApp(t)
	report := NewDefaultAuditor().Run(context.Background(), app)
	names := make([]string, len(report.Results))
	for index, result := range report.Results {
		names[index] = result.Name
	}
	want := []string{
		"application.lifecycle",
		"configuration.production",
		"database.connectivity",
		"database.startup_policy",
		"database.tls",
		"filesystem.runtime",
		"http.hosts",
		"http.operational_access",
		"http.security_headers",
		"http.tls",
		"migrations.status",
		"observability.telemetry",
		"routes.automatic_dispatch",
		"routes.snapshot",
	}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("默认部署检查集合错误: want=%v got=%v", want, names)
	}
	if !report.Failed(false) || !report.Failed(true) {
		t.Fatalf("未初始化测试应用必须阻断部署: %#v", report.Results)
	}
	warningOnly := Report{Results: []Result{{Name: "warning", Level: LevelWarn, Message: "review"}}}
	if warningOnly.Failed(false) || !warningOnly.Failed(true) {
		t.Fatal("严格模式必须把警告升级为部署阻断")
	}
}

func TestDefaultAuditorEnforcesPostgreSQLTLSForNamedConnections(t *testing.T) {
	for _, tc := range []struct {
		name, policy string
		params       interface{}
		level        Level
	}{
		{name: "默认 verify-full", level: LevelPass},
		{name: "显式 verify-full", params: map[string]interface{}{"sslmode": "verify-full"}, level: LevelPass},
		{name: "强类型 map[string]string verify-full", params: map[string]string{"sslmode": "verify-full"}, level: LevelPass},
		{name: "强类型空 map[string]string", params: map[string]string{}, level: LevelPass},
		{name: "强类型 map[string]string disable", params: map[string]string{"sslmode": "disable"}, level: LevelFail},
		{name: "禁用 TLS", params: map[string]interface{}{"sslmode": "disable"}, level: LevelFail},
		{name: "允许降级明文", params: map[string]interface{}{"sslmode": "prefer"}, level: LevelFail},
		{name: "仅加密", params: map[string]interface{}{"sslmode": "require"}, level: LevelFail},
		{name: "仅校验证书链", params: map[string]interface{}{"sslmode": "verify-ca"}, level: LevelFail},
		{name: "显式空值", params: map[string]interface{}{"sslmode": ""}, level: LevelFail},
		{name: "非字符串覆盖", params: map[string]interface{}{"sslmode": false}, level: LevelFail},
		{name: "禁止输出参数值", params: map[string]interface{}{"sslmode": "secret-marker"}, level: LevelFail},
		{name: "禁用数据库", policy: "disabled", params: map[string]interface{}{"sslmode": "disable"}, level: LevelPass},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app, configuration := newDeployTestApp(t)
			if err := configuration.Set("app.database_startup_policy", tc.policy); err != nil {
				t.Fatal(err)
			}
			if err := configuration.Set("database", map[string]interface{}{
				"default": "primary",
				"connections": map[string]interface{}{
					"primary":   map[string]interface{}{"type": "sqlite"},
					"reporting": map[string]interface{}{"type": "pgsql", "params": tc.params},
				},
			}); err != nil {
				t.Fatal(err)
			}
			for _, check := range NewDefaultAuditor().checks {
				if check.Name() != "database.tls" {
					continue
				}
				result := check.Run(context.Background(), app)
				if result.Level != tc.level {
					t.Fatalf("TLS 检查结果为 %#v，期望 %s", result, tc.level)
				}
				if tc.level == LevelFail && (!strings.Contains(result.Message, "reporting") || !strings.Contains(result.Message, "verify-full") || strings.Contains(result.Message, "secret-marker")) {
					t.Fatalf("TLS 门禁应指出命名连接和要求，且不输出参数值: %#v", result)
				}
				return
			}
			t.Fatal("默认发布审计未注册 database.tls")
		})
	}
}

func TestDefaultAuditorEnforcesMongoTLSForNamedConnections(t *testing.T) {
	for _, test := range []struct {
		name   string
		params map[string]any
		level  Level
	}{
		{name: "默认 TLS", level: LevelPass},
		{name: "关闭绕过选项仍安全", params: map[string]any{"tlsAllowInvalidCertificates": "false"}, level: LevelPass},
		{name: "允许失效证书", params: map[string]any{"tlsAllowInvalidCertificates": "true"}, level: LevelFail},
		{name: "允许错误主机名", params: map[string]any{"sslAllowInvalidHostnames": "true"}, level: LevelFail},
		{name: "禁用 TLS", params: map[string]any{"ssl": "false"}, level: LevelFail},
		{name: "关闭 OCSP 端点检查", params: map[string]any{"tlsDisableOCSPEndpointCheck": "true"}, level: LevelFail},
		{name: "禁止输出参数值", params: map[string]any{"tlsInsecure": "private-marker"}, level: LevelFail},
	} {
		t.Run(test.name, func(t *testing.T) {
			app, configuration := newDeployTestApp(t)
			if err := configuration.Set("database.connections.analytics", map[string]any{"type": "mongo", "params": test.params}); err != nil {
				t.Fatal(err)
			}
			result := checkDatabaseTLS(t.Context(), app)
			if result.Level != test.level {
				t.Fatalf("MongoDB 生产发布门禁结果为 %#v，期望 %s", result, test.level)
			}
			if test.level == LevelFail && (!strings.Contains(result.Message, "analytics") || strings.Contains(result.Message, "private-marker")) {
				t.Fatalf("审计应指出连接名，避免输出参数值: %#v", result)
			}
		})
	}
	app, configuration := newDeployTestApp(t)
	if err := configuration.Set("database.connections.analytics_typed.type", "mongo"); err != nil {
		t.Fatal(err)
	}
	if err := configuration.Set("database.connections.analytics_typed.params", map[string]string{"tls": "true", "tlsAllowInvalidCertificates": "false"}); err != nil {
		t.Fatal(err)
	}
	if result := checkDatabaseTLS(t.Context(), app); result.Level != LevelPass {
		t.Fatalf("强类型 map[string]string Mongo TLS 参数应通过: %#v", result)
	}
}
