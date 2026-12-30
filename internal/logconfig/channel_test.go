package logconfig

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/log"
)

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
	factory := Factory{DefaultPath: t.TempDir(), Location: time.UTC}
	testCases := []map[string]interface{}{
		{"type": "unknown"},
		{"type": "file", "unknown": true},
		{"type": "file", "max_files": -1},
		{"type": "file", "level": []interface{}{"info", 7}},
	}
	for _, config := range testCases {
		if logger, err := factory.Channel(config, false); err == nil {
			if logger != nil {
				_ = logger.Close()
			}
			t.Fatalf("非法日志通道配置应返回错误: %#v", config)
		}
	}
}

func TestLogFileIntegerBoundariesBeforeNarrowing(t *testing.T) {
	for _, field := range []string{"retention_days", "max_files"} {
		for _, value := range []int64{-1, math.MinInt32 - 1, -1 << 32, -1<<32 + 1, 0, 1, math.MaxInt32, math.MaxInt32 + 1} {
			options, err := readLogFileOptions(map[string]any{field: value})
			if value < 0 || value > int64(math.MaxInt) {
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
	factory := Factory{DefaultPath: t.TempDir(), Location: time.UTC}
	logger, err := factory.Channel(map[string]interface{}{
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

func TestChannelRequiresResolverOnlyForExplicitPath(t *testing.T) {
	root := t.TempDir()
	factory := Factory{DefaultPath: filepath.Join(root, "default")}
	for _, values := range []map[string]any{nil, {"path": ""}, {"path": "  "}} {
		logger, err := factory.Channel(values, false)
		if err != nil {
			t.Fatalf("使用默认日志目录不需要解析器，实际错误 %v", err)
		}
		if err := logger.Close(); err != nil {
			t.Fatal(err)
		}
	}
	requested := filepath.Join(root, "audit")
	logger, err := factory.Channel(map[string]any{"path": requested}, false)
	if logger != nil {
		_ = logger.Close()
	}
	if logger != nil || err == nil || !strings.Contains(err.Error(), "路径解析器") {
		t.Fatalf("显式路径缺少解析器时应返回配置错误，得到 %v", err)
	}
	if _, err := os.Stat(requested); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("不得绕过解析器创建指定的目录，实际错误 %v", err)
	}
}

func TestChannelPathsAndLevelInheritance(t *testing.T) {
	base := t.TempDir()
	factory := Factory{
		DefaultPath: filepath.Join(base, "logs"), Location: time.UTC,
		ResolvePath:  func(name string) (string, error) { return filepath.Join(base, name), nil },
		GlobalLevels: []string{"error"},
	}
	for _, test := range []struct {
		name    string
		values  map[string]any
		console bool
		info    bool
	}{
		{"继承全局级别", map[string]any{"level": []string{}}, false, false},
		{"通道覆盖全局级别", map[string]any{"path": "audit", "level": []string{" INFO "}}, true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			logger, err := factory.Channel(test.values, test.console)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = logger.Close() })
			if logger.IsLevelEnabled(log.LevelInfo) != test.info || logger.IsLevelEnabled(log.LevelError) == test.info {
				t.Fatal("日志级别继承或覆盖顺序错误")
			}
		})
	}
}

func TestUnsupportedLogChannelOptions(t *testing.T) {
	for _, values := range []map[string]any{
		{"json": "true"}, {"single": true}, {"apart_level": []string{"info"}},
		{"apart_level": 1}, {"processor": "custom"}, {"format": ""}, {"format": "%s"},
		{"path": 1}, {"type": ""}, {"level": 1},
	} {
		factory := Factory{DefaultPath: t.TempDir()}
		if logger, err := factory.Channel(values, false); err == nil {
			_ = logger.Close()
			t.Fatalf("不支持的日志选项未被拒绝 %v", values)
		}
	}
}
