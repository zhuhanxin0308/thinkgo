package framework

import (
	stdcontext "context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/config"
	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/debug"
	"github.com/zhuhanxin0308/thinkgo/v3/health"
	"github.com/zhuhanxin0308/thinkgo/v3/metrics"
	"github.com/zhuhanxin0308/thinkgo/v3/route"
)

// TestDatabaseReadinessHidesInternalError 验证数据库故障进入 readiness，但不会被探针 JSON 泄露。
func TestDatabaseReadinessHidesInternalError(t *testing.T) {
	app := &App{health: health.NewRegistry()}
	app.setDatabaseReadinessError(errors.New("mysql password=secret"))
	app.registerDatabaseReadinessCheck()

	report := app.health.Readiness(stdcontext.Background())
	if report.Healthy() || report.HTTPStatus() != http.StatusServiceUnavailable {
		t.Fatalf("数据库不可用时 readiness 必须失败: %#v", report)
	}
	payload, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("序列化 readiness 报告失败: %v", err)
	}
	if strings.Contains(string(payload), "secret") {
		t.Fatalf("readiness JSON 不得包含底层错误: %s", payload)
	}

	app.setDatabaseReadinessError(nil)
	if report = app.health.Readiness(stdcontext.Background()); !report.Healthy() {
		t.Fatalf("数据库恢复后 readiness 应通过: %#v", report)
	}
}

// TestOperationalRoutesEnforceRestrictedSourceNetworks 验证运维端点只接受显式 CIDR 白名单中的直连来源。
func TestOperationalRoutesEnforceRestrictedSourceNetworks(t *testing.T) {
	zeroPolicyApp := &App{health: health.NewRegistry()}
	zeroPolicyRequest := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "http://localhost"+OperationalLivenessPath, nil))
	zeroPolicyRequest.Raw().RemoteAddr = "127.0.0.1:42100"
	if response := zeroPolicyApp.livenessRouteWithHealth(zeroPolicyApp.health, zeroPolicyRequest); response.GetStatus() != http.StatusNotFound {
		t.Fatalf("未初始化访问策略必须失败关闭: status=%d", response.GetStatus())
	}

	app := &App{
		health:                     health.NewRegistry(),
		operationalAccess:          OperationalAccessRestricted,
		operationalAllowedPrefixes: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
	}
	allowed := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "http://localhost"+OperationalLivenessPath, nil))
	allowed.Raw().RemoteAddr = "127.0.0.25:42100"
	if response := app.livenessRouteWithHealth(app.health, allowed); response.GetStatus() != http.StatusOK {
		t.Fatalf("白名单来源应允许访问存活端点: status=%d", response.GetStatus())
	}

	denied := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "http://localhost"+OperationalLivenessPath, nil))
	denied.Raw().RemoteAddr = "203.0.113.10:42100"
	if response := app.livenessRouteWithHealth(app.health, denied); response.GetStatus() != http.StatusNotFound {
		t.Fatalf("非白名单来源应隐藏运维端点: status=%d", response.GetStatus())
	}
}

func TestOperationalRoutesMatchMappedCIDRWithoutBroadeningAccess(t *testing.T) {
	app := &App{
		config:                   config.NewConfig(),
		route:                    route.NewRouter(),
		health:                   health.NewRegistry(),
		metrics:                  metrics.NewRegistry(),
		metricsEnabled:           true,
		operationalRoutesEnabled: true,
	}
	if err := app.config.Set("app.operational_routes_allowed_cidrs", []string{"::ffff:127.0.0.19/120", "::1/128"}); err != nil {
		t.Fatal(err)
	}
	app.applyApplicationPolicies()
	if err := app.StartupError(); err != nil {
		t.Fatal(err)
	}
	app.metrics.Enable()
	app.registerOperationalRoutes()
	for _, path := range []string{OperationalLivenessPath, OperationalReadinessPath, OperationalMetricsPath} {
		for _, tc := range []struct {
			source string
			status int
		}{
			{"127.0.0.25:42100", http.StatusOK},
			{"[::ffff:127.0.0.25]:42100", http.StatusOK},
			{"[::1]:42100", http.StatusOK},
			{"127.0.1.25:42100", http.StatusNotFound},
			{"[::ffff:203.0.113.10]:42100", http.StatusNotFound},
		} {
			request := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "http://localhost"+path, nil))
			request.Raw().RemoteAddr = tc.source
			matched, _, err := app.route.Match(request)
			if err != nil || matched == nil {
				t.Fatalf("运维路由匹配失败: %v", err)
			}
			response := matched.Handler().(func(*fwcontext.Request) *fwcontext.Response)(request)
			if got := response.GetStatus(); got != tc.status {
				t.Errorf("%s 来源 %s 得到 %d，期望 %d", path, tc.source, got, tc.status)
			}
		}
	}
}

// TestOperationalRoutesUseSafeFrameworkHandlers 验证运维端点由框架路由统一管理，且指标端点受开关控制。
func TestOperationalRoutesUseSafeFrameworkHandlers(t *testing.T) {
	app := &App{
		route:             route.NewRouter(),
		health:            health.NewRegistry(),
		metrics:           metrics.NewRegistry(),
		operationalAccess: OperationalAccessPublic,
	}
	app.metricsEnabled = true
	app.metrics.Enable()
	app.registerOperationalRoutes()

	for _, path := range []string{OperationalLivenessPath, OperationalReadinessPath, OperationalMetricsPath} {
		request := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "http://example.com"+path, nil))
		matched, _, err := app.route.Match(request)
		if err != nil || matched == nil {
			t.Fatalf("运维端点 %q 未注册: route=%v err=%v", path, matched, err)
		}
		handler, ok := matched.Handler().(func(*fwcontext.Request) *fwcontext.Response)
		if !ok {
			t.Fatalf("运维端点 %q 的处理器类型不安全: %T", path, matched.Handler())
		}
		response := handler(request)
		if response == nil || response.GetStatus() != http.StatusOK {
			t.Fatalf("运维端点 %q 未返回成功响应: %#v", path, response)
		}
	}
}

// TestNewAppEnablesMetricsFromConfig 验证配置启用指标时应用初始化会打开注册表。
func TestNewAppEnablesMetricsFromConfig(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	configPath := filepath.Join(basePath, "config")
	appConfigPath := filepath.Join(configPath, "app.json")
	appConfig, err := os.ReadFile(appConfigPath)
	if err != nil {
		t.Fatalf("读取应用配置失败: %v", err)
	}
	appConfig = []byte(strings.Replace(string(appConfig), "{\n", "{\n  \"metrics_enable\": true,\n", 1))
	if err := os.WriteFile(appConfigPath, appConfig, 0o600); err != nil {
		t.Fatalf("写入指标配置失败: %v", err)
	}
	app := mustBuildTestApp(t, basePath)
	t.Cleanup(func() { _ = app.Close() })
	if app.metrics == nil || !app.metrics.Enabled() {
		t.Fatalf("配置启用后指标注册表未开启: %#v", app.metrics)
	}
	if err := app.log.Close(); err != nil {
		t.Fatalf("关闭测试日志失败: %v", err)
	}
}

func TestOperationalMetricsHonorsRegistryState(t *testing.T) {
	app := &App{operationalAccess: OperationalAccessPublic}
	registry := metrics.NewRegistry()
	registry.Enable()
	registry.Observe(http.StatusServiceUnavailable, time.Millisecond)
	response := app.metricsRouteWithRegistry(registry, nil)
	if response.GetStatus() != http.StatusOK || response.GetHeader("Cache-Control") != "no-store" ||
		string(response.GetBody()) != registry.Prometheus()+app.requestTaskPrometheus() {
		t.Fatal("公开运维端点没有返回完整的 HTTP 与任务指标")
	}
	registry.Disable()
	response = app.metricsRouteWithRegistry(registry, nil)
	if response.GetStatus() != http.StatusNotFound || strings.Contains(string(response.GetBody()), "thinkgo_") {
		t.Fatal("关闭采集后仍输出了部分指标")
	}
}

// TestRequestTaskMetricsReflectActualCleanup 验证指标区分真实在途任务、运维请求、拒绝和完成。
func TestRequestTaskMetricsReflectActualCleanup(t *testing.T) {
	app := &App{}
	request, err := app.AcquireRequestTask(1, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer request.Release()
	operational, err := app.AcquireOperationalRequestTask(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer operational.Release()
	if _, err := app.AcquireRequestTask(1, time.Second); !errors.Is(err, ErrRequestTaskCapacity) {
		t.Fatalf("容量满时应拒绝业务请求: %v", err)
	}
	for _, expected := range []string{
		"thinkgo_request_tasks_active 2\n",
		"thinkgo_request_tasks_operational_active 1\n",
		"thinkgo_request_tasks_completed_total 0\n",
		"thinkgo_request_tasks_rejected_total 1\n",
		"thinkgo_request_tasks_shutdown_timeouts_total 0\n",
	} {
		if !strings.Contains(app.requestTaskPrometheus(), expected) {
			t.Fatalf("缺少当前生命周期指标 %q", expected)
		}
	}
	request.Release()
	operational.Release()
	if output := app.requestTaskPrometheus(); !strings.Contains(output, "thinkgo_request_tasks_active 0\n") || !strings.Contains(output, "thinkgo_request_tasks_completed_total 2\n") {
		t.Fatalf("真实清理完成后指标未归还容量: %s", output)
	}
}

// TestCreateAppTraceMatchesThinkPHPConfig 验证 Html 默认值和 Console 类型均来自 trace 配置。
func TestCreateAppTraceMatchesThinkPHPConfig(t *testing.T) {
	manager := debug.NewDebug()
	defaultTrace, err := createAppTrace(map[string]interface{}{}, manager, nil)
	if err != nil || defaultTrace.Type != "Html" || defaultTrace.Channel != "" || defaultTrace.Debug != manager {
		t.Fatalf("默认 Trace 配置错误: trace=%#v err=%v", defaultTrace, err)
	}
	consoleTrace, err := createAppTrace(map[string]interface{}{"type": "Console", "channel": "file"}, manager, nil)
	if err != nil || consoleTrace.Type != "Console" || consoleTrace.Channel != "file" {
		t.Fatalf("Console Trace 配置错误: trace=%#v err=%v", consoleTrace, err)
	}
}

// TestCreateAppTraceRejectsInvalidBuiltins 验证非法类型和控制字符不会静默回退。
func TestCreateAppTraceRejectsInvalidBuiltins(t *testing.T) {
	for _, configuration := range []map[string]interface{}{
		{"type": "Unknown"},
		{"type": 1},
		{"channel": "file\nnext"},
	} {
		if trace, err := createAppTrace(configuration, debug.NewDebug(), nil); err == nil || trace != nil {
			t.Fatalf("非法 Trace 配置应失败: config=%#v trace=%#v err=%v", configuration, trace, err)
		}
	}
}
