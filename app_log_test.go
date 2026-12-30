package framework

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"github.com/zhuhanxin0308/thinkgo/v3/env"
	"github.com/zhuhanxin0308/thinkgo/v3/log"
	"github.com/zhuhanxin0308/thinkgo/v3/view"
)

// TestInitializeAppliesLogRetentionConfiguration 验证应用配置会完整传递文件数量和容量治理参数。
func TestInitializeAppliesLogRetentionConfiguration(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	logDirectory := filepath.Join(basePath, "runtime", "managed-log")
	if err := os.MkdirAll(logDirectory, 0o700); err != nil {
		t.Fatalf("创建日志目录失败: %v", err)
	}
	now := time.Now()
	for offset := 1; offset <= 2; offset++ {
		filename := filepath.Join(logDirectory, now.AddDate(0, 0, -offset).Format("2006-01-02")+".log")
		if err := os.WriteFile(filename, []byte("old"), 0o600); err != nil {
			t.Fatalf("创建旧日志失败: %v", err)
		}
	}
	logConfig := fmt.Sprintf(`{
  "default": "file",
  "channels": {
    "file": {
      "type": "file",
      "path": %q,
      "max_file_size": 1048576,
      "retention_days": 30,
      "max_files": 1,
      "max_total_size": 1048576
    }
  }
}`, filepath.ToSlash(logDirectory))
	if err := os.WriteFile(filepath.Join(basePath, "config", "log.json"), []byte(logConfig), 0o600); err != nil {
		t.Fatalf("覆盖日志配置失败: %v", err)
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
	if err := app.StartupError(); err != nil {
		t.Fatalf("应用初始化失败: %v", err)
	}
	app.log.Info("trigger retention")
	if err := app.log.Flush(context.Background()); err != nil {
		t.Fatalf("刷盘应用日志失败: %v", err)
	}

	entries, err := os.ReadDir(logDirectory)
	if err != nil {
		t.Fatalf("读取日志目录失败: %v", err)
	}
	logCount := 0
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) == ".log" {
			logCount++
		}
	}
	if logCount != 1 {
		t.Fatalf("max_files=1 时应只保留当前日志，实际为 %d 个", logCount)
	}
}

// TestInitializeReportsInvalidLogDirectory 验证日志目录初始化失败会进入启动错误而非延迟静默失败。
func TestInitializeReportsInvalidLogDirectory(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	invalidPath := filepath.Join(basePath, "runtime", "not-a-directory")
	if err := os.MkdirAll(filepath.Dir(invalidPath), 0o700); err != nil {
		t.Fatalf("创建运行目录失败: %v", err)
	}
	if err := os.WriteFile(invalidPath, []byte("file"), 0o600); err != nil {
		t.Fatalf("创建冲突文件失败: %v", err)
	}
	logConfig := fmt.Sprintf(`{
  "default": "file",
  "channels": {
    "file": {"type": "file", "path": %q}
  }
}`, filepath.ToSlash(invalidPath))
	if err := os.WriteFile(filepath.Join(basePath, "config", "log.json"), []byte(logConfig), 0o600); err != nil {
		t.Fatalf("覆盖日志配置失败: %v", err)
	}

	app, _ := initializeTestApp(t, basePath)
	err := app.StartupError()
	if err == nil || !strings.Contains(err.Error(), "日志目录") {
		t.Fatalf("无效日志目录应产生明确启动错误，实际为 %v", err)
	}
}

// TestReadLogFileOptionsUsesStrictIntegerSemantics 验证日志容量配置拒绝小数、字符串和 int64 溢出。
func TestReadLogFileOptionsUsesStrictIntegerSemantics(t *testing.T) {
	options, err := readLogFileOptions(map[string]interface{}{
		"max_file_size":  int64(1024),
		"retention_days": float64(7),
		"max_files":      uint16(12),
		"max_total_size": json.Number("4096"),
	})
	if err != nil {
		t.Fatalf("合法日志配置解析失败: %v", err)
	}
	if options.MaxFileSize != 1024 || options.RetentionDays != 7 || options.MaxFiles != 12 || options.MaxTotalSize != 4096 {
		t.Fatalf("日志配置解析结果错误: %#v", options)
	}

	invalidCases := []map[string]interface{}{
		{"max_file_size": 1.5},
		{"retention_days": "30"},
		{"max_files": true},
		{"max_total_size": uint64(1) << 63},
		{"max_total_size": json.Number("1.25")},
	}
	for _, invalid := range invalidCases {
		if _, err := readLogFileOptions(invalid); err == nil {
			t.Fatalf("非法日志整数配置应返回错误: %#v", invalid)
		}
	}
}

// TestCreateAppLogChannelRejectsUnsupportedAndNegativeConfiguration 验证通道构造不会对错误类型或负数配置静默回退。
func TestCreateAppLogChannelRejectsUnsupportedAndNegativeConfiguration(t *testing.T) {
	app := &App{BasePath: t.TempDir()}
	testCases := []map[string]interface{}{
		{"type": "unknown"},
		{"type": "file", "unknown": true},
		{"type": "file", "max_files": -1},
		{"type": "file", "level": []interface{}{"info", 7}},
	}
	for _, config := range testCases {
		if logger, err := createAppLogChannel(app, config, false); err == nil {
			if logger != nil {
				_ = logger.Close()
			}
			t.Fatalf("非法日志通道配置应返回错误: %#v", config)
		}
	}
}

// TestCreateAppLogChannelUsesRuntimePathForEmptyThinkPHPPath 验证 ThinkPHP
// 默认空 path 会落到 runtime/log，而不是被当作非法配置。
func TestCreateAppLogChannelUsesRuntimePathForEmptyThinkPHPPath(t *testing.T) {
	basePath := t.TempDir()
	app := &App{BasePath: basePath, RuntimePath: filepath.Join(basePath, "runtime")}
	logger, err := createAppLogChannel(app, map[string]interface{}{"type": "file", "path": ""}, false)
	if err != nil {
		t.Fatalf("ThinkPHP 默认日志路径不应失败: %v", err)
	}
	t.Cleanup(func() { _ = logger.Close() })
	if info, statErr := os.Stat(filepath.Join(basePath, "runtime", "log")); statErr != nil || !info.IsDir() {
		t.Fatalf("空 path 应创建 runtime/log: info=%#v err=%v", info, statErr)
	}
}

// TestCreateAppLogChannelResolvesRelativePathFromApplicationRoot 验证日志路径不依赖进程工作目录。
func TestCreateAppLogChannelResolvesRelativePathFromApplicationRoot(t *testing.T) {
	basePath := t.TempDir()
	app := &App{BasePath: basePath}
	logger, err := createAppLogChannel(app, map[string]interface{}{
		"type": "file",
		"path": filepath.Join("runtime", "relative-log"),
	}, false)
	if err != nil {
		t.Fatalf("创建相对路径日志通道失败: %v", err)
	}
	defer func() { _ = logger.Close() }()
	expected := filepath.Join(basePath, "runtime", "relative-log")
	if info, err := os.Stat(expected); err != nil || !info.IsDir() {
		t.Fatalf("相对日志目录应创建在应用根目录下，路径=%s 错误=%v", expected, err)
	}
}

// TestInitializeReportsMissingDefaultLogChannel 验证默认通道不存在时不会静默使用构造期临时日志器。
func TestInitializeReportsMissingDefaultLogChannel(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	if err := os.WriteFile(
		filepath.Join(basePath, "config", "log.json"),
		[]byte(`{"default":"missing","channels":{"file":{"type":"file"}}}`),
		0o600,
	); err != nil {
		t.Fatalf("覆盖日志配置失败: %v", err)
	}

	app, _ := initializeTestApp(t, basePath)
	err := app.StartupError()
	if err == nil || !strings.Contains(err.Error(), "默认日志通道") {
		t.Fatalf("缺失默认日志通道应产生启动错误，实际为 %v", err)
	}
}

// TestLogChannelLevelPrecedencePreservesDefaultChannelAndInheritsGlobalLevel 验证顶层 log.level
// 省略或为空时不会抹掉默认通道的 level，且未声明通道 level 时继承顶层非空 log.level。
func TestLogChannelLevelPrecedencePreservesDefaultChannelAndInheritsGlobalLevel(t *testing.T) {
	t.Run("仅默认通道声明level且省略顶层level", func(t *testing.T) {
		basePath := t.TempDir()
		writeTestAppConfigFiles(t, basePath)
		logConfig := `{"default":"file","channels":{"file":{"type":"file","level":["error"]}}}`
		if err := os.WriteFile(filepath.Join(basePath, "config", "log.json"), []byte(logConfig), 0o600); err != nil {
			t.Fatal(err)
		}
		app := mustBuildTestConsoleApp(t, basePath)
		t.Cleanup(func() { _ = app.Close() })
		if app.Log().IsLevelEnabled("debug") || app.Log().IsLevelEnabled("info") || !app.Log().IsLevelEnabled("error") {
			t.Fatalf("默认通道 level=[\"error\"] 被重置: debug=%t info=%t error=%t",
				app.Log().IsLevelEnabled("debug"), app.Log().IsLevelEnabled("info"), app.Log().IsLevelEnabled("error"))
		}
	})

	t.Run("仅默认通道声明level且顶层level为空数组", func(t *testing.T) {
		basePath := t.TempDir()
		writeTestAppConfigFiles(t, basePath)
		logConfig := `{"default":"file","level":[],"channels":{"file":{"type":"file","level":["error"]}}}`
		if err := os.WriteFile(filepath.Join(basePath, "config", "log.json"), []byte(logConfig), 0o600); err != nil {
			t.Fatal(err)
		}
		app := mustBuildTestConsoleApp(t, basePath)
		t.Cleanup(func() { _ = app.Close() })
		if app.Log().IsLevelEnabled("debug") || app.Log().IsLevelEnabled("warning") || !app.Log().IsLevelEnabled("error") {
			t.Fatalf("顶层空 level=[] 不应覆盖默认通道 level: debug=%t warning=%t error=%t",
				app.Log().IsLevelEnabled("debug"), app.Log().IsLevelEnabled("warning"), app.Log().IsLevelEnabled("error"))
		}
	})

	t.Run("仅设顶层level时默认通道与未声明level的命名通道继承该级别", func(t *testing.T) {
		basePath := t.TempDir()
		writeTestAppConfigFiles(t, basePath)
		logConfig := `{"default":"file","level":["warning"],"channels":{"file":{"type":"file"},"audit":{"type":"file","path":"runtime/audit-log"}}}`
		if err := os.WriteFile(filepath.Join(basePath, "config", "log.json"), []byte(logConfig), 0o600); err != nil {
			t.Fatal(err)
		}
		app := mustBuildTestConsoleApp(t, basePath)
		t.Cleanup(func() { _ = app.Close() })
		for name, logger := range map[string]interface {
			IsLevelEnabled(string) bool
		}{"default": app.Log(), "audit": app.Log().Channel("audit")} {
			if logger.IsLevelEnabled("info") || !logger.IsLevelEnabled("warning") {
				t.Fatalf("通道 %s 未正确继承顶层 warning 级别: info=%t warning=%t", name, logger.IsLevelEnabled("info"), logger.IsLevelEnabled("warning"))
			}
		}
	})

	t.Run("顶层level与通道level同时存在时通道级显式配置优先", func(t *testing.T) {
		basePath := t.TempDir()
		writeTestAppConfigFiles(t, basePath)
		logConfig := `{"default":"file","level":["warning"],"channels":{"file":{"type":"file","level":["error"]},"audit":{"type":"file","path":"runtime/audit-log"}}}`
		if err := os.WriteFile(filepath.Join(basePath, "config", "log.json"), []byte(logConfig), 0o600); err != nil {
			t.Fatal(err)
		}
		app := mustBuildTestConsoleApp(t, basePath)
		t.Cleanup(func() { _ = app.Close() })
		if app.Log().IsLevelEnabled("warning") || !app.Log().IsLevelEnabled("error") {
			t.Fatalf("默认通道显式 level=[\"error\"] 应优先于顶层 warning: warning=%t error=%t",
				app.Log().IsLevelEnabled("warning"), app.Log().IsLevelEnabled("error"))
		}
		audit := app.Log().Channel("audit")
		if audit.IsLevelEnabled("info") || !audit.IsLevelEnabled("warning") {
			t.Fatalf("未声明 level 的命名通道仍应继承顶层 warning: info=%t warning=%t",
				audit.IsLevelEnabled("info"), audit.IsLevelEnabled("warning"))
		}
	})
}

// 配置按 int64 读取，必须在窄化为平台 int 之前验证两个非负参数。
func TestLogFileIntegerBoundariesBeforeNarrowing(t *testing.T) {
	for _, field := range []string{"retention_days", "max_files"} {
		for _, value := range []int64{-1, math.MinInt32 - 1, -1 << 32, -1<<32 + 1, 0, 1, math.MaxInt32, math.MaxInt32 + 1} {
			options, err := readLogFileOptions(map[string]any{field: value})
			if value < 0 || value > int64(maxIntValue()) {
				if err == nil {
					t.Errorf("%s 意外接受 %d，得到 %+v", field, value, options)
				}
				continue
			}
			if err != nil || field == "retention_days" && int64(options.RetentionDays) != value || field == "max_files" && int64(options.MaxFiles) != value {
				t.Errorf("%s 未无损接收 %d: %+v, %v", field, value, options, err)
			}
		}
	}
}

// TestReadLogOverflowPolicy 验证日志溢出策略配置只接受明确的 sync/drop 值，并保持缺省同步语义。
func TestReadLogOverflowPolicy(t *testing.T) {
	tests := []struct {
		name     string
		value    interface{}
		expected log.OverflowPolicy
	}{
		{name: "missing", value: nil, expected: log.OverflowSync},
		{name: "sync", value: "sync", expected: log.OverflowSync},
		{name: "drop", value: "DROP", expected: log.OverflowDrop},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			policy, err := readLogOverflowPolicy(map[string]interface{}{"overflow_policy": testCase.value})
			if err != nil || policy != testCase.expected {
				t.Fatalf("日志溢出策略解析错误: policy=%d err=%v", policy, err)
			}
		})
	}
	for _, invalid := range []interface{}{"async", 1, true} {
		if _, err := readLogOverflowPolicy(map[string]interface{}{"overflow_policy": invalid}); err == nil {
			t.Fatalf("非法日志溢出策略应返回错误: %#v", invalid)
		}
	}
}

// TestCreateAppLogChannelRejectsInvalidOverflowPolicy 验证非法溢出策略在启动配置阶段不会静默回退。
func TestCreateAppLogChannelRejectsInvalidOverflowPolicy(t *testing.T) {
	app := &App{BasePath: t.TempDir()}
	logger, err := createAppLogChannel(app, map[string]interface{}{
		"type":            "file",
		"overflow_policy": "async",
	}, false)
	if logger != nil {
		_ = logger.Close()
	}
	if err == nil {
		t.Fatal("非法日志溢出策略必须阻断通道创建")
	}
	if !errors.Is(err, log.ErrInvalidOverflowPolicy) {
		t.Fatalf("非法日志溢出策略应保留明确错误链，实际为 %v", err)
	}
}

// TestLogCloseConfigurationDisablesAllLevels 验证关闭配置独立于全局级别，且后续级别设置不能重新启用日志。
func TestLogCloseConfigurationDisablesAllLevels(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		levels string
	}{
		{name: "默认级别", levels: "null"},
		{name: "空级别", levels: "[]"},
		{name: "错误级别", levels: `["error"]`},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			basePath := t.TempDir()
			writeTestAppConfigFiles(t, basePath)
			configuration := `{"close":true,"level":` + testCase.levels + `,"default":"file","channels":{"file":{"type":"file","path":"runtime/closed-log"}}}`
			if err := os.WriteFile(filepath.Join(basePath, "config", "log.json"), []byte(configuration), 0o600); err != nil {
				t.Fatalf("写入日志关闭配置失败: %v", err)
			}
			app := NewConsoleAppUninitialized(basePath)
			t.Cleanup(func() {
				if err := app.Close(); err != nil {
					t.Errorf("关闭日志配置测试应用失败: %v", err)
				}
			})
			original := app.Log()
			if err := app.Initialize(); err != nil {
				t.Fatalf("有效关闭配置不应阻断应用初始化: %v", err)
			}
			logger, err := ResolveServiceAs[*log.Log](app, ServiceLog)
			if err != nil || logger == nil || logger != app.Log() || logger == original {
				t.Fatalf("关闭日志 Provider 未同步替换实例: original=%p resolved=%p facade=%p err=%v", original, logger, app.Log(), err)
			}
			assertApplicationLogDisabled(t, logger)
			for _, levels := range [][]string{nil, {log.LevelError, log.LevelInfo}} {
				logger.SetLevels(levels)
				assertApplicationLogDisabled(t, logger)
			}
			logger.InfoCtx("关闭配置回归", map[string]any{"password": "private", "order_id": 42})
			if err := logger.Flush(context.Background()); err != nil {
				t.Fatalf("关闭配置下 Flush 应正常结束: %v", err)
			}
			if err := original.Flush(context.Background()); !errors.Is(err, log.ErrLogClosed) {
				t.Fatalf("Provider 应关闭被替换的初始日志器，实际为 %v", err)
			}
			if _, err := os.Stat(filepath.Join(basePath, "runtime", "closed-log")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("关闭日志不应创建文件驱动目录，实际为 %v", err)
			}
		})
	}
}

func assertApplicationLogDisabled(t *testing.T, logger *log.Log) {
	t.Helper()
	for _, level := range []string{
		log.LevelEmergency, log.LevelAlert, log.LevelCritical, log.LevelError,
		log.LevelWarning, log.LevelNotice, log.LevelInfo, log.LevelDebug, log.LevelSQL,
		"custom", " ERROR ",
	} {
		if logger.IsLevelEnabled(level) {
			t.Errorf("log.close=true 不应开启级别 %q", level)
		}
	}
}

// TestLogCloseConfigurationKeepsStrictValidation 验证禁用输出仍保留顶层配置的启动错误，不静默接受错误配置。
func TestLogCloseConfigurationKeepsStrictValidation(t *testing.T) {
	for _, testCase := range []struct {
		name          string
		configuration string
		message       string
	}{
		{name: "未知字段", configuration: `{"close":true,"channels":{},"unexpected":true}`, message: "未知字段"},
		{name: "错误级别类型", configuration: `{"close":true,"channels":{},"level":"error"}`, message: "level"},
		{name: "错误通道容器", configuration: `{"close":true,"channels":[]}`, message: "channels"},
		{name: "错误关闭类型", configuration: `{"close":"true","channels":{}}`, message: "close"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			basePath := t.TempDir()
			writeTestAppConfigFiles(t, basePath)
			if err := os.WriteFile(filepath.Join(basePath, "config", "log.json"), []byte(testCase.configuration), 0o600); err != nil {
				t.Fatalf("写入无效日志配置失败: %v", err)
			}
			_, err := initializeTestConsoleApp(t, basePath)
			if err == nil || !strings.Contains(err.Error(), testCase.message) {
				t.Fatalf("无效关闭配置必须保留明确启动错误 %q，实际为 %v", testCase.message, err)
			}
		})
	}
}

type lifecycleLogCountingError struct {
	calls int
}

func (failure *lifecycleLogCountingError) Error() string {
	failure.calls++
	return "生命周期测试错误"
}

// TestLifecycleLogFiltersBeforeErrorEvaluation 验证生命周期日志在错误转换前过滤，开启时继续报告。
func TestLifecycleLogFiltersBeforeErrorEvaluation(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		level     string
		wantCalls int
	}{
		{name: "过滤错误", level: log.LevelInfo, wantCalls: 0},
		{name: "开启错误", level: log.LevelError, wantCalls: 1},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			logger := log.NewLog()
			logger.SetLevels([]string{testCase.level})
			t.Cleanup(func() { _ = logger.Close() })
			app := &App{log: logger}
			failure := &lifecycleLogCountingError{}
			app.logLifecycleError("生命周期失败", failure)
			if failure.calls != testCase.wantCalls {
				t.Fatalf("错误求值次数为 %d，期望 %d", failure.calls, testCase.wantCalls)
			}
		})
	}
}

type filteredControllerViewDriver struct {
	controllerDebugViewDriver
	failure error
	renders int
}

func (driver *filteredControllerViewDriver) Display(io.Writer, string, map[string]interface{}) error {
	driver.renders++
	return driver.failure
}

// TestControllerViewFiltersErrorLogging 验证日志过滤不会跳过渲染或改变安全的错误页面。
func TestControllerViewFiltersErrorLogging(t *testing.T) {
	for _, mode := range []string{"disabled", "filtered", "enabled"} {
		t.Run(mode, func(t *testing.T) {
			capture := &databaseWarningCaptureDriver{}
			logger := newCallsiteTestLogger(t, mode, capture)
			failure := &lifecycleLogCountingError{}
			driver := &filteredControllerViewDriver{failure: failure}
			manager := view.NewView(nil, nil)
			if err := manager.SetDriver(driver); err != nil {
				t.Fatalf("安装错误视图驱动失败: %v", err)
			}
			controller := &Controller{App: &App{view: manager, log: logger}}
			if body := controller.View("private-template"); body != "页面渲染出错，请稍后再试" {
				t.Fatalf("日志配置改变了安全的视图错误响应: %q", body)
			}
			if driver.renders != 1 {
				t.Fatalf("日志过滤不得跳过视图驱动，实际渲染 %d 次", driver.renders)
			}
			wantCalls := 0
			if mode == "enabled" {
				wantCalls = 1
			}
			if failure.calls != wantCalls {
				t.Errorf("视图日志错误求值次数为 %d，期望 %d", failure.calls, wantCalls)
			}
			if err := logger.Flush(context.Background()); err != nil {
				t.Fatalf("刷新视图日志失败: %v", err)
			}
			if logged := strings.Contains(capture.messages(), "模板渲染失败 [private-template]"); logged != (mode == "enabled") {
				t.Fatalf("视图错误记录与级别不一致: %q", capture.messages())
			}
		})
	}
}

// Windows 等平台的时钟精度不能保证时间戳唯一，包级序号覆盖子用例与重复运行。
var filteredWarningConnectorSequence atomic.Uint64

type filteredWarningDatabaseConnector struct {
	failure error
}

func (connector *filteredWarningDatabaseConnector) Connect(db.Config) (db.Connection, error) {
	return nil, connector.failure
}

// TestDatabaseConnectionFiltersLoggingOnly 验证关闭日志保留 readiness、required 启动错误与重试行为。
func TestDatabaseConnectionFiltersLoggingOnly(t *testing.T) {
	for _, policy := range []DatabaseStartupPolicy{DatabaseStartupDegraded, DatabaseStartupRequired} {
		for _, mode := range []string{"disabled", "filtered", "enabled"} {
			t.Run(string(policy)+"/"+mode, func(t *testing.T) {
				capture := &databaseWarningCaptureDriver{}
				logger := newCallsiteTestLogger(t, mode, capture)
				failure := &lifecycleLogCountingError{}
				connectorName := fmt.Sprintf("filtered_warning_%d", filteredWarningConnectorSequence.Add(1))
				if err := db.RegisterConnector(connectorName, &filteredWarningDatabaseConnector{failure: failure}); err != nil {
					t.Fatalf("注册连接失败测试驱动失败: %v", err)
				}
				manager := db.NewManager("primary")
				t.Cleanup(func() { _ = manager.Close() })
				app := &App{dbManager: manager, env: env.NewEnv(), log: logger, databaseStartupPolicy: policy}
				app.initDatabaseConnections(map[string]interface{}{
					"connections": map[string]interface{}{
						"primary": map[string]interface{}{"type": connectorName, "database": "test"},
					},
				}, "primary")
				if app.databaseReadinessError() != failure {
					t.Fatal("关闭日志不得丢失 readiness 的原始失败")
				}
				wantCalls := 0
				if mode == "enabled" {
					wantCalls++
				}
				if policy == DatabaseStartupRequired {
					// required 的业务错误包装本身需要错误文本，不能被日志开关跳过。
					wantCalls++
					if !errors.Is(app.StartupError(), failure) {
						t.Fatal("关闭日志不得移除 required 策略的启动失败")
					}
				} else if app.StartupError() != nil {
					t.Fatal("degraded 策略不应因日志配置而阻断启动")
				}
				if failure.calls != wantCalls {
					t.Errorf("连接初始化错误求值次数为 %d，期望 %d", failure.calls, wantCalls)
				}
				if policy == DatabaseStartupDegraded {
					failure.calls = 0
					if connection, err := manager.Default(); connection != nil || !errors.Is(err, failure) {
						t.Fatal("关闭日志不得移除惰性重试或改变原始错误链")
					}
					// Manager 返回给调用方的错误包装必须继续执行。
					if failure.calls != wantCalls+1 {
						t.Errorf("重试错误求值次数为 %d，期望 %d", failure.calls, wantCalls+1)
					}
				}
				if err := logger.Flush(context.Background()); err != nil {
					t.Fatalf("刷新连接警告失败: %v", err)
				}
				if logged := strings.Contains(capture.messages(), `数据库连接 "primary" 失败`); logged != (mode == "enabled") {
					t.Fatalf("连接警告与级别不一致: %q", capture.messages())
				}
			})
		}
	}
}

func newCallsiteTestLogger(t *testing.T, mode string, capture *databaseWarningCaptureDriver) *log.Log {
	t.Helper()
	var logger *log.Log
	if mode == "disabled" {
		logger = log.NewDisabledLog()
	} else {
		logger = log.NewLog(capture)
		if mode == "filtered" {
			logger.SetLevels([]string{log.LevelInfo})
		}
	}
	t.Cleanup(func() { _ = logger.Close() })
	return logger
}
