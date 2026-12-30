package framework

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"github.com/zhuhanxin0308/thinkgo/v3/env"
	frameworkLog "github.com/zhuhanxin0308/thinkgo/v3/log"
)

// TestReadDatabaseConfigReadsTimestampValueType 验证数据库配置文件中的时间戳值类型能正确读入。
func TestReadDatabaseConfigReadsTimestampValueType(t *testing.T) {
	config, err := readDatabaseConfig(map[string]interface{}{
		"type":                 "mysql",
		"auto_timestamp":       true,
		"timestamp_value_type": "unix",
	})
	if err != nil {
		t.Fatalf("读取数据库配置失败: %v", err)
	}

	if config.TimestampValueType != db.TimestampValueTypeUnix {
		t.Fatalf("时间戳值类型读取错误，实际为 %q", config.TimestampValueType)
	}
}

// TestReadDatabaseConfigReadsConnectionParams 验证数据库连接参数会从配置文件进入连接器。
func TestReadDatabaseConfigReadsConnectionParams(t *testing.T) {
	config, err := readDatabaseConfig(map[string]interface{}{
		"type": "pgsql",
		"params": map[string]interface{}{
			"sslmode":         "verify-full",
			"connect_timeout": "10",
			"encrypt":         "true",
		},
	})
	if err != nil {
		t.Fatalf("读取数据库参数失败: %v", err)
	}

	if config.Params["sslmode"] != "verify-full" {
		t.Fatalf("数据库连接参数 sslmode 读取错误，实际为 %q", config.Params["sslmode"])
	}
	if config.Params["connect_timeout"] != "10" || config.Params["encrypt"] != "true" {
		t.Fatalf("数据库连接参数类型转换错误，实际为 %#v", config.Params)
	}
}

// TestApplyDatabaseFallbacksUsesUnixTimestampValueTypeByDefault 验证数据库配置缺省时仍回退到 Unix 秒模式，
// 避免运行环境漏配后重新写入 datetime 字符串。
func TestApplyDatabaseFallbacksUsesUnixTimestampValueTypeByDefault(t *testing.T) {
	config := db.Config{}
	applyDatabaseFallbacks(&config)

	if config.TimestampValueType != db.TimestampValueTypeUnix {
		t.Fatalf("默认时间戳值类型应为 unix，实际为 %q", config.TimestampValueType)
	}
}

// TestReadDatabaseConfigKeepsDiagnosticFlagsIndependent 验证两个数据库诊断开关不会互相覆盖。
func TestReadDatabaseConfigKeepsDiagnosticFlagsIndependent(t *testing.T) {
	config, err := readDatabaseConfig(map[string]interface{}{
		"type":        "mysql",
		"debug":       false,
		"trigger_sql": true,
	})
	if err != nil {
		t.Fatalf("读取数据库诊断配置失败: %v", err)
	}
	if config.Debug {
		t.Fatal("debug=false 不应被 trigger_sql=true 覆盖")
	}
	if !config.TriggerSQL {
		t.Fatal("trigger_sql=true 应独立保留")
	}
}

// TestAppStartsWithoutDatabaseConfiguration 验证数据库配置完全缺失时，
// 应用仍可启动并真实使用非数据库模块。
func TestAppStartsWithoutDatabaseConfiguration(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	if err := os.Remove(filepath.Join(basePath, "config", "database.json")); err != nil {
		t.Fatalf("删除数据库配置失败: %v", err)
	}

	app := mustBuildTestApp(t, basePath)
	if app == nil {
		t.Fatal("缺少数据库配置时应用仍应保持可用")
	}
	t.Cleanup(func() { _ = app.Close() })

	if startupErr := app.StartupError(); startupErr != nil {
		t.Fatalf("缺少数据库配置不应产生启动错误，实际为 %v", startupErr)
	}
	if app.db != nil {
		t.Fatal("缺少数据库配置时不应创建默认数据库连接")
	}
	if app.dbManager == nil {
		t.Fatal("缺少数据库配置时仍应创建数据库管理器")
	}
	if connection, err := app.dbManager.Default(); connection != nil || !errors.Is(err, db.ErrConnectionNotFound) {
		t.Fatalf("查询空管理器的默认连接应返回连接不存在，connection=%v err=%v", connection, err)
	}
	if connection, err := app.dbManager.Default(); connection != nil || !errors.Is(err, db.ErrConnectionNotFound) {
		t.Fatalf("重复查询不得制造默认连接，connection=%v err=%v", connection, err)
	}

	const cacheKey = "database_optional_startup"
	const cacheValue = "available"
	if err := app.cache.Set(cacheKey, cacheValue, 0); err != nil {
		t.Fatalf("缺少数据库配置时写入缓存失败: %v", err)
	}
	value, found, err := app.cache.Get(cacheKey)
	if err != nil {
		t.Fatalf("缺少数据库配置时读取缓存失败: %v", err)
	}
	if !found || value != cacheValue {
		t.Fatalf("缓存读写结果错误，found=%v value=%#v", found, value)
	}
}

// TestExplicitDatabasePoliciesHandleMissingConfiguration 验证显式数据库策略不会把缺失配置误判为可用依赖。
func TestExplicitDatabasePoliciesHandleMissingConfiguration(t *testing.T) {
	for _, test := range []struct {
		name             string
		policy           DatabaseStartupPolicy
		wantStartupError bool
		wantReady        bool
	}{
		{name: "required", policy: DatabaseStartupRequired, wantStartupError: true, wantReady: false},
		{name: "degraded", policy: DatabaseStartupDegraded, wantStartupError: false, wantReady: false},
		{name: "disabled", policy: DatabaseStartupDisabled, wantStartupError: false, wantReady: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			basePath := t.TempDir()
			writeTestAppConfigFiles(t, basePath)
			if err := os.Remove(filepath.Join(basePath, "config", "database.json")); err != nil {
				t.Fatalf("删除数据库配置失败: %v", err)
			}
			setDatabaseStartupPolicyForTest(t, basePath, test.policy)

			app, _ := initializeTestApp(t, basePath)
			startupErr := app.StartupError()
			if test.wantStartupError != (startupErr != nil) {
				t.Fatalf("策略 %s 的启动错误状态不符: %v", test.policy, startupErr)
			}
			if test.wantStartupError && !errors.Is(startupErr, db.ErrDatabaseUnavailable) {
				t.Fatalf("required 缺失配置应保留数据库不可用根因: %v", startupErr)
			}
			report := app.health.Readiness(context.Background())
			if report.Healthy() != test.wantReady {
				t.Fatalf("策略 %s 的 readiness 状态不符: %#v", test.policy, report)
			}
		})
	}
}

func setDatabaseStartupPolicyForTest(t *testing.T, basePath string, policy DatabaseStartupPolicy) {
	t.Helper()
	appConfigPath := filepath.Join(basePath, "config", "app.json")
	appConfig, err := os.ReadFile(appConfigPath)
	if err != nil {
		t.Fatalf("读取应用配置失败: %v", err)
	}
	configured := strings.Replace(string(appConfig), `"app_env": "test",`, `"app_env": "test",`+"\n  \"database_startup_policy\": \""+string(policy)+"\",", 1)
	if err = os.WriteFile(appConfigPath, []byte(configured), 0o600); err != nil {
		t.Fatalf("写入数据库启动策略失败: %v", err)
	}
}

// TestDatabaseUnavailableDriverHardening 验证显式有效配置引用未注册驱动时，
// 框架只记录连接警告，不产生致命启动错误。
func TestDatabaseUnavailableDriverHardening(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	setDatabaseStartupPolicyForTest(t, basePath, DatabaseStartupDegraded)
	driverName := fmt.Sprintf("unregistered_driver_%d", time.Now().UnixNano())
	configuration := fmt.Sprintf(`{
  "default": "primary",
  "connections": {
    "primary": {"type": %q, "database": "test_db"}
  }
}`, driverName)
	if err := os.WriteFile(filepath.Join(basePath, "config", "database.json"), []byte(configuration), 0o600); err != nil {
		t.Fatalf("写入未注册驱动配置失败: %v", err)
	}

	app := mustBuildTestApp(t, basePath)
	t.Cleanup(func() { _ = app.Close() })
	if startupErr := app.StartupError(); startupErr != nil {
		t.Fatalf("未注册数据库驱动不应阻塞应用启动，实际为 %v", startupErr)
	}
	if app.db != nil {
		t.Fatal("未注册数据库驱动不应产生默认连接")
	}
	if app.dbManager == nil {
		t.Fatal("连接初始化失败时仍应保留数据库管理器")
	}
	if connection, err := app.dbManager.Default(); connection != nil || !errors.Is(err, db.ErrConnectorNotFound) {
		t.Fatalf("降级连接重试应保留驱动缺失的实际原因，connection=%v err=%v", connection, err)
	}

	const cacheKey = "unregistered_driver_startup"
	if err := app.cache.Set(cacheKey, "available", 0); err != nil {
		t.Fatalf("数据库驱动不可用时写入缓存失败: %v", err)
	}
	if value, found, err := app.cache.Get(cacheKey); err != nil || !found || value != "available" {
		t.Fatalf("数据库驱动不可用时缓存读写结果错误，found=%v value=%#v err=%v", found, value, err)
	}
	if err := app.log.Flush(context.Background()); err != nil {
		t.Fatalf("刷新连接初始化警告失败: %v", err)
	}
	logs := readDatabaseHardeningLogs(t, filepath.Join(basePath, "runtime", "log"))
	if !strings.Contains(logs, "[WARNING]") || !strings.Contains(logs, driverName) || !strings.Contains(logs, "应用仍可启动") {
		t.Fatalf("未注册驱动应记录可恢复的连接警告，实际日志为 %q", logs)
	}
}

// TestDatabaseExplicitConfigurationHardening 验证显式存在的错误数据库配置
// 仍按严格模式记录致命启动错误。
func TestDatabaseExplicitConfigurationHardening(t *testing.T) {
	validConnection := fmt.Sprintf(`{"primary":{"type":%q,"database":"test"}}`, appInitConnectorName)
	tests := []struct {
		name          string
		configuration string
		errorText     string
	}{
		{name: "空对象", configuration: `{}`, errorText: "database 配置不能为空"},
		{name: "空默认连接", configuration: `{"default":"","connections":` + validConnection + `}`, errorText: "database.default"},
		{name: "默认连接类型错误", configuration: `{"default":1,"connections":` + validConnection + `}`, errorText: "database.default"},
		{name: "连接定义缺失", configuration: `{"default":"primary"}`, errorText: "database.connections"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			basePath := t.TempDir()
			writeTestAppConfigFiles(t, basePath)
			if err := os.WriteFile(filepath.Join(basePath, "config", "database.json"), []byte(test.configuration), 0o600); err != nil {
				t.Fatalf("写入错误数据库配置失败: %v", err)
			}

			app, _ := initializeTestApp(t, basePath)
			startupErr := app.StartupError()
			if startupErr == nil || !errors.Is(startupErr, db.ErrInvalidDatabaseConfig) {
				t.Fatalf("显式错误数据库配置应产生 ErrInvalidDatabaseConfig，实际为 %v", startupErr)
			}
			if !strings.Contains(startupErr.Error(), test.errorText) {
				t.Fatalf("启动错误应包含 %q，实际为 %v", test.errorText, startupErr)
			}
		})
	}
}

func readDatabaseHardeningLogs(t *testing.T, directory string) string {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatalf("读取应用日志目录失败: %v", err)
	}
	var content strings.Builder
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".log" {
			continue
		}
		data, readErr := os.ReadFile(filepath.Join(directory, entry.Name()))
		if readErr != nil {
			t.Fatalf("读取应用日志 %s 失败: %v", entry.Name(), readErr)
		}
		content.Write(data)
	}
	return content.String()
}

// TestReadDatabaseConfigRejectsUnknownAndWrongTypedFields 验证配置拼写和类型错误不会被吞掉。
func TestReadDatabaseConfigRejectsUnknownAndWrongTypedFields(t *testing.T) {
	cases := []map[string]interface{}{
		{"type": 1},
		{"type": "mysql", "debug": "true"},
		{"type": "mysql", "max_open_conns": 1.5},
		{"type": "mysql", "max_idle_conns": -1},
		{"type": "mysql", "unknown_option": true},
		{"type": "mysql", "params": map[string]interface{}{"timeout": 10}},
	}
	for index, config := range cases {
		if _, err := readDatabaseConfig(config); !errors.Is(err, db.ErrInvalidDatabaseConfig) {
			t.Fatalf("第 %d 个非法配置应返回 ErrInvalidDatabaseConfig，实际为 %v", index, err)
		}
	}
}

// TestAppDoesNotPromoteNonDefaultConnection 验证默认连接缺失时不会选择第一个成功连接。
func TestAppDoesNotPromoteNonDefaultConnection(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	connectorName := fmt.Sprintf("app_default_hardening_%d", time.Now().UnixNano())
	if err := db.RegisterConnector(connectorName, &initTestConnector{}); err != nil {
		t.Fatalf("注册测试连接器失败: %v", err)
	}
	configuration := fmt.Sprintf(`{
  "default": "primary",
  "connections": {
    "analytics": {"type": %q, "database": "analytics"}
  }
}`, connectorName)
	if err := os.WriteFile(filepath.Join(basePath, "config", "database.json"), []byte(configuration), 0o600); err != nil {
		t.Fatalf("写入数据库配置失败: %v", err)
	}
	app, _ := initializeTestApp(t, basePath)
	if app.db != nil {
		t.Fatal("非默认连接不得被提升为 ServiceDB")
	}
	if startupErr := app.StartupError(); startupErr == nil || !strings.Contains(startupErr.Error(), "primary") {
		t.Fatalf("默认连接缺失应进入启动错误，实际为 %v", startupErr)
	}
}

// failingTestConnector 始终返回连接错误的测试连接器，模拟数据库不可用场景。
type failingTestConnector struct {
	err error
}

func (c *failingTestConnector) Connect(_ db.Config) (db.Connection, error) {
	return nil, c.err
}

// TestDatabaseConnectionFailureDoesNotBlockStartup 验证数据库连接失败（网络不通等运行环境问题）
// 不会阻塞 Web 框架启动。ServiceDB 应不可用，StartupError 应为 nil。
func TestDatabaseConnectionFailureDoesNotBlockStartup(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	setDatabaseStartupPolicyForTest(t, basePath, DatabaseStartupDegraded)

	// 注册一个始终连接失败的连接器
	connectorName := fmt.Sprintf("fail_connect_%d", time.Now().UnixNano())
	connectErr := errors.New("dial tcp 127.0.0.1:3306: connection refused")
	if err := db.RegisterConnector(connectorName, &failingTestConnector{err: connectErr}); err != nil {
		t.Fatalf("注册失败连接器失败: %v", err)
	}

	// 写入使用该连接器的数据库配置
	configuration := fmt.Sprintf(`{
  "default": "mysql",
  "connections": {
    "mysql": {"type": %q, "database": "test_db"}
  }
}`, connectorName)
	if err := os.WriteFile(filepath.Join(basePath, "config", "database.json"), []byte(configuration), 0o600); err != nil {
		t.Fatalf("写入数据库配置失败: %v", err)
	}

	app, _ := initializeTestApp(t, basePath)

	// 核心断言：连接失败不应产生致命启动错误
	if startupErr := app.StartupError(); startupErr != nil {
		t.Fatalf("数据库连接失败不应产生致命启动错误，实际为: %v", startupErr)
	}

	// ServiceDB 应不可用（默认连接未建立），但 ServiceDBManager 应已创建
	if app.db != nil {
		t.Fatal("连接失败时 ServiceDB 应不可用")
	}
	if app.dbManager == nil {
		t.Fatal("即使连接失败，ServiceDBManager 仍应被创建")
	}
}

// TestRequiredDatabaseConnectionFailureBlocksStartup 验证 required 策略把默认数据库故障升级为启动错误。
func TestRequiredDatabaseConnectionFailureBlocksStartup(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	appConfigPath := filepath.Join(basePath, "config", "app.json")
	appConfig, err := os.ReadFile(appConfigPath)
	if err != nil {
		t.Fatalf("读取应用配置失败: %v", err)
	}
	configured := strings.Replace(string(appConfig), `"app_env": "test",`, `"app_env": "test",`+"\n  \"database_startup_policy\": \"required\",", 1)
	if err = os.WriteFile(appConfigPath, []byte(configured), 0o600); err != nil {
		t.Fatalf("写入 required 数据库策略失败: %v", err)
	}

	connectorName := fmt.Sprintf("required_fail_connect_%d", time.Now().UnixNano())
	connectErr := errors.New("required database unavailable")
	if err = db.RegisterConnector(connectorName, &failingTestConnector{err: connectErr}); err != nil {
		t.Fatalf("注册 required 失败连接器失败: %v", err)
	}
	databaseConfig := fmt.Sprintf(`{
  "default": "mysql",
  "connections": {
    "mysql": {"type": %q, "database": "test_db"}
  }
}`, connectorName)
	if err = os.WriteFile(filepath.Join(basePath, "config", "database.json"), []byte(databaseConfig), 0o600); err != nil {
		t.Fatalf("写入 required 数据库配置失败: %v", err)
	}

	app, _ := initializeTestApp(t, basePath)
	if startupErr := app.StartupError(); !errors.Is(startupErr, connectErr) {
		t.Fatalf("required 默认数据库故障必须阻断启动: %v", startupErr)
	}
}

// TestDatabaseConfigStructuralErrorStillBlocks 验证数据库配置的结构性错误
// （如非法字段名）仍然是致命启动错误，不会被连接容错逻辑误放行。
func TestDatabaseConfigStructuralErrorStillBlocks(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)

	// 写入包含非法字段的数据库配置
	configuration := `{
  "default": "mysql",
  "connections": {
    "mysql": {"type": "mysql", "database": "test_db", "unknown_field": "bad"}
  }
}`
	if err := os.WriteFile(filepath.Join(basePath, "config", "database.json"), []byte(configuration), 0o600); err != nil {
		t.Fatalf("写入数据库配置失败: %v", err)
	}

	app, _ := initializeTestApp(t, basePath)

	// 配置结构性错误应仍然产生致命启动错误
	startupErr := app.StartupError()
	if startupErr == nil {
		t.Fatal("数据库配置结构性错误应产生致命启动错误")
	}
	if !strings.Contains(startupErr.Error(), "unknown_field") {
		t.Fatalf("启动错误应包含非法字段名，实际为: %v", startupErr)
	}
}

func TestDatabasePoolBudgetConfigParsing(t *testing.T) {
	for _, value := range []interface{}{0, 80, int64(80), json.Number("80")} {
		raw := map[string]interface{}{"type": "mysql", "max_open_conns": 60, "max_open_conns_limit": value}
		got, err := readDatabaseConfig(raw)
		if err != nil {
			t.Fatalf("value=%v: %v", value, err)
		}
		if got.MaxOpenConns != 60 || (value != 0 && got.MaxOpenConnsLimit != 80) {
			t.Fatalf("parsed config=%+v", got)
		}
		raw["max_open_conns_limit"] = 1
		if got.MaxOpenConnsLimit == 1 {
			t.Fatal("parsed config aliases input")
		}
	}
	for _, value := range []interface{}{-1, 59, true, "80", nil, 80.5, json.Number("9223372036854775808")} {
		_, err := readDatabaseConfig(map[string]interface{}{"type": "mysql", "max_open_conns": 60, "max_open_conns_limit": value})
		if !errors.Is(err, db.ErrInvalidDatabaseConfig) {
			t.Fatalf("accepted budget %v: %v", value, err)
		}
	}
	for _, kind := range []string{"mongo", "neo4j"} {
		_, err := readDatabaseConfig(map[string]interface{}{"type": kind, "max_open_conns_limit": 80})
		if !errors.Is(err, db.ErrInvalidDatabaseConfig) {
			t.Fatalf("unsupported backend %s silently accepted budget: %v", kind, err)
		}
	}
}

func TestDatabasePoolBudgetBlocksLazyConnection(t *testing.T) {
	base := t.TempDir()
	writeTestAppConfigFiles(t, base)
	path := filepath.Join(base, "over-budget.db")
	raw := map[string]interface{}{"default": "primary", "connections": map[string]interface{}{
		"primary": map[string]interface{}{"type": "sqlite", "database": path, "max_open_conns": 81, "max_open_conns_limit": 80},
	}}
	content, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "config", "database.json"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	app := NewApp(base)
	defer func() { _ = app.Close() }()
	err = app.Initialize()
	if !errors.Is(err, db.ErrInvalidDatabaseConfig) {
		t.Fatalf("invalid lazy config not rejected at startup: %v", err)
	}
	if app.db != nil {
		t.Fatal("invalid config installed a database")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lazy startup opened database file: %v", err)
	}
}

type secretFailureDatabaseConnector struct{}

func (*secretFailureDatabaseConnector) Connect(db.Config) (db.Connection, error) {
	return nil, errors.New("dial postgres://user:uri-secret@db.internal/app password=plain-secret token=token-secret")
}

type databaseWarningCaptureDriver struct {
	mu      sync.Mutex
	entries []*frameworkLog.LogEntry
}

func (d *databaseWarningCaptureDriver) SaveEntries(entries []*frameworkLog.LogEntry) error {
	d.mu.Lock()
	d.entries = append(d.entries, entries...)
	d.mu.Unlock()
	return nil
}

func (d *databaseWarningCaptureDriver) WriteEntry(entry *frameworkLog.LogEntry) error {
	return d.SaveEntries([]*frameworkLog.LogEntry{entry})
}

func (*databaseWarningCaptureDriver) Close() error { return nil }

func (d *databaseWarningCaptureDriver) messages() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var builder strings.Builder
	for _, entry := range d.entries {
		if entry != nil {
			builder.WriteString(entry.Message)
			builder.WriteByte('\n')
		}
	}
	return builder.String()
}

// TestDatabaseConnectionWarningsRedactCredentials 验证连接器错误日志保留连接名但不泄露 DSN 凭据。
func TestDatabaseConnectionWarningsRedactCredentials(t *testing.T) {
	connectorName := fmt.Sprintf("secret_failure_%d", time.Now().UnixNano())
	if err := db.RegisterConnector(connectorName, &secretFailureDatabaseConnector{}); err != nil {
		t.Fatalf("注册敏感错误测试连接器失败: %v", err)
	}
	driver := &databaseWarningCaptureDriver{}
	logger := frameworkLog.NewLog(driver)
	t.Cleanup(func() { _ = logger.Close() })
	app := &App{dbManager: db.NewManager("primary"), env: env.NewEnv(), log: logger}
	app.initDatabaseConnections(map[string]interface{}{
		"connections": map[string]interface{}{
			"primary": map[string]interface{}{"type": connectorName, "database": "app"},
		},
	}, "primary")
	if err := logger.Flush(context.Background()); err != nil {
		t.Fatalf("刷新数据库连接警告失败: %v", err)
	}
	message := driver.messages()
	if !strings.Contains(message, `数据库连接 "primary" 失败`) {
		t.Fatalf("连接警告应保留连接名，实际为 %q", message)
	}
	for _, secret := range []string{"uri-secret", "plain-secret", "token-secret"} {
		if strings.Contains(message, secret) {
			t.Fatalf("连接警告泄露敏感值 %q，实际为 %q", secret, message)
		}
	}
	if !strings.Contains(message, "[REDACTED]") {
		t.Fatalf("连接警告应显示脱敏占位符，实际为 %q", message)
	}
}

func TestIssue47MySQLDSNRedaction(t *testing.T) {
	for _, message := range []string{
		"connect alice:dsn-secret@tcp(db.internal:3306)/app failed",
		"connect alice:dsn-secret@unix(/var/run/mysql.sock)/app failed",
		"alice:p@ss/word:dsn-secret@tcp(localhost)/app",
		"alice:line\ndsn-secret@tcp6([::1])/app",
	} {
		result := redactDatabaseConnectionError(errors.New(message))
		if strings.Contains(result, "dsn-secret") || !strings.Contains(result, "[REDACTED]") {
			t.Fatalf("DSN credential escaped redaction: %s", result)
		}
	}
	ordinary := "dial tcp 127.0.0.1:3306: connection refused"
	if got := redactDatabaseConnectionError(errors.New(ordinary)); got != ordinary {
		t.Fatalf("diagnostic corrupted: %q", got)
	}
}

func TestIssue47NativeDSNDoesNotDependOnASCIIUsername(t *testing.T) {
	for _, username := range []string{"", "!!!", "用户", "δοκιμή", "user name", "a:b"} {
		for _, network := range []string{"tcp(localhost:3306)", "tcp4(localhost:3306)", "tcp6([::1]:3306)", "unix(/tmp/mysql.sock)"} {
			t.Run(username+"/"+network, func(t *testing.T) {
				message := "connect " + username + ":test-only-password@" + network + "/app failed"
				got := redactDatabaseConnectionError(errors.New(message))
				if strings.Contains(got, "test-only-password") || !strings.Contains(got, "[REDACTED]") {
					t.Fatalf("native DSN not redacted for %q: %s", username, got)
				}
			})
		}
	}
}

func TestProductionDatabaseProviderRejectsInsecureMongoTLSBeforeDial(t *testing.T) {
	for _, test := range []struct {
		name, environment string
		params            map[string]any
		reject            bool
	}{
		{name: "生产默认开启验证", environment: "production"},
		{name: "安全显式配置", environment: "prod", params: map[string]any{"ssl": "TRUE", "tlsInsecure": "false"}},
		{name: "关闭证书验证", environment: "production", params: map[string]any{"sslInsecure": "true"}, reject: true},
		{name: "关闭主机名验证", environment: "release", params: map[string]any{"tlsAllowInvalidHostnames": "true"}, reject: true},
		{name: "关闭 TLS", environment: "production", params: map[string]any{"tls": "false"}, reject: true},
		{name: "重复的 TLS 别名", environment: "production", params: map[string]any{"tls": "true", "ssl": "true"}, reject: true},
		{name: "关闭证书吊销检查", environment: "production", params: map[string]any{"tlsDisableCertificateRevocationCheck": "true"}, reject: true},
		{name: "关闭 OCSP 端点检查", environment: "production", params: map[string]any{"tlsDisableOCSPEndpointCheck": "true"}, reject: true},
		{name: "本地显式覆盖", environment: "test", params: map[string]any{"tlsInsecure": "true"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			app := NewAppUninitialized(t.TempDir())
			t.Cleanup(func() { _ = app.Close() })
			app.databaseStartupPolicy = DatabaseStartupLazy
			if err := app.config.Set("app.app_env", test.environment); err != nil {
				t.Fatal(err)
			}
			configuration := map[string]any{
				"default": "primary",
				"connections": map[string]any{
					"primary": map[string]any{"type": "mongo", "hostname": "127.0.0.1", "hostport": "27017", "database": "orders", "params": test.params},
				},
			}
			if err := app.config.Set("database", configuration); err != nil {
				t.Fatal(err)
			}
			if err := (&appDatabaseProvider{}).Initialize(app); err != nil {
				t.Fatal(err)
			}
			startupErr := app.StartupError()
			if test.reject {
				if !errors.Is(startupErr, db.ErrInvalidDatabaseConfig) || !strings.Contains(startupErr.Error(), "primary") {
					t.Fatalf("生产错误应在连接前定位到命名配置: %v", startupErr)
				}
			} else if startupErr != nil {
				t.Fatalf("有效配置应通过惰性数据库启动: %v", startupErr)
			}
		})
	}
}
