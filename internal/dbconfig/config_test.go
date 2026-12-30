package dbconfig

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/db"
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

func TestIssue47MySQLDSNRedaction(t *testing.T) {
	for _, message := range []string{
		"connect alice:dsn-secret@tcp(db.internal:3306)/app failed",
		"connect alice:dsn-secret@unix(/var/run/mysql.sock)/app failed",
		"alice:p@ss/word:dsn-secret@tcp(localhost)/app",
		"alice:line\ndsn-secret@tcp6([::1])/app",
	} {
		result := RedactConnectionError(errors.New(message))
		if strings.Contains(result, "dsn-secret") || !strings.Contains(result, "[REDACTED]") {
			t.Fatalf("DSN credential escaped redaction: %s", result)
		}
	}
	ordinary := "dial tcp 127.0.0.1:3306: connection refused"
	if got := RedactConnectionError(errors.New(ordinary)); got != ordinary {
		t.Fatalf("diagnostic corrupted: %q", got)
	}
}

func TestIssue47NativeDSNDoesNotDependOnASCIIUsername(t *testing.T) {
	for _, username := range []string{"", "!!!", "用户", "δοκιμή", "user name", "a:b"} {
		for _, network := range []string{"tcp(localhost:3306)", "tcp4(localhost:3306)", "tcp6([::1]:3306)", "unix(/tmp/mysql.sock)"} {
			t.Run(username+"/"+network, func(t *testing.T) {
				message := "connect " + username + ":test-only-password@" + network + "/app failed"
				got := RedactConnectionError(errors.New(message))
				if strings.Contains(got, "test-only-password") || !strings.Contains(got, "[REDACTED]") {
					t.Fatalf("native DSN not redacted for %q: %s", username, got)
				}
			})
		}
	}
}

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

func TestDatabaseTypedParameters(t *testing.T) {
	params, err := readDatabaseParams(map[string]string{"sslmode": "verify-full"})
	if err != nil || params["sslmode"] != "verify-full" {
		t.Fatalf("readDatabaseParams 未支持强类型 map[string]string: params=%v err=%v", params, err)
	}
	if _, err := readDatabaseParams(map[string]string{" ": "invalid"}); err == nil || !reflect.DeepEqual(err != nil, true) {
		t.Fatalf("readDatabaseParams 应拒绝空白键: %v", err)
	}
	if empty, err := readDatabaseParams(map[string]string{}); err != nil || empty != nil {
		t.Fatalf("readDatabaseParams 空 map[string]string 应返回 nil: %v %v", empty, err)
	}
	cfg, err := readDatabaseConfig(map[string]interface{}{
		"type":     "pgsql",
		"hostname": "127.0.0.1",
		"database": "app",
		"params":   map[string]string{"sslmode": "verify-full"},
	})
	if err != nil || cfg.Params["sslmode"] != "verify-full" || cfg.TimestampValueType != db.TimestampValueTypeUnix {
		t.Fatalf("readDatabaseConfig 未正确处理 map[string]string params: cfg=%+v err=%v", cfg, err)
	}
}

func TestDatabaseConnectionOptionContracts(t *testing.T) {
	for _, fields := range []map[string]any{
		{"rw_separate": "yes"}, {"rw_separate": true}, {"break_reconnect": true},
		{"fields_strict": false}, {"fields_strict": 1}, {"master_num": 2},
		{"deploy": 1}, {"slave_no": "1"}, {"params": 1}, {"params": map[string]any{" ": "x"}},
	} {
		fields["type"] = "mysql"
		if _, err := readDatabaseConfig(fields); !errors.Is(err, db.ErrInvalidDatabaseConfig) {
			t.Fatalf("非法连接选项 %v 返回错误 %v", fields, err)
		}
	}
	_, err := readDatabaseConfig(map[string]any{
		"type": "mysql", "rw_separate": false, "break_reconnect": false,
		"deploy": 0, "fields_strict": true, "master_num": 1, "slave_no": "",
	})
	if err != nil {
		t.Fatalf("兼容的集中式数据库默认值被拒绝，错误 %v", err)
	}
}

func TestDatabaseDefaultsAndTimeFields(t *testing.T) {
	for _, kind := range []string{"int", "timestamp", "datetime", "date"} {
		var cfg db.Config
		err := applyThinkPHPDatabaseDefaults(map[string]any{
			"auto_timestamp": kind, "datetime_field": " created_at,updated_at ",
			"datetime_format": "Y-m-d H:i:s", "time_query_rule": map[string]any{},
		}, &cfg)
		if err != nil || !cfg.AutoTimestamp || cfg.TimestampValueType != kind ||
			cfg.CreateTimeField != "created_at" || cfg.UpdateTimeField != "updated_at" {
			t.Fatalf("数据库时间配置 %q 解析错误，结果 %+v，错误 %v", kind, cfg, err)
		}
	}
	cfg := db.Config{AutoTimestamp: true}
	if err := applyThinkPHPDatabaseDefaults(map[string]any{"auto_timestamp": false}, &cfg); err != nil || cfg.AutoTimestamp {
		t.Fatalf("显式关闭时间戳未生效，错误 %v", err)
	}
	for _, fields := range []map[string]any{
		{"time_query_rule": map[string]any{"custom": 1}}, {"datetime_format": "custom"},
		{"datetime_field": 1}, {"datetime_field": "created_at,"},
		{"auto_timestamp": 1}, {"auto_timestamp": "unsupported"},
	} {
		if err := applyThinkPHPDatabaseDefaults(fields, &cfg); !errors.Is(err, db.ErrInvalidDatabaseConfig) {
			t.Fatalf("非法默认值 %v 返回错误 %v", fields, err)
		}
	}
}

func TestDatabaseDefaultConnectionContract(t *testing.T) {
	for _, fields := range []map[string]any{
		nil, {"other": true}, {"default": 1}, {"default": " main"}, {"default": "../main"},
	} {
		if _, err := DefaultConnection(fields); err == nil {
			t.Fatalf("不应接受默认连接配置 %v", fields)
		}
	}
	if name, err := DefaultConnection(map[string]any{"default": "main"}); name != "main" || err != nil {
		t.Fatalf("默认连接解析失败，得到 %q，错误 %v", name, err)
	}
}

func TestParseValidatesMongoTLSOnlyForProductionConnections(t *testing.T) {
	fields := map[string]any{"type": "mongo", "params": map[string]any{"tls": "false"}}
	if _, err := Parse(nil, fields, false); err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(nil, fields, true); !errors.Is(err, db.ErrInvalidDatabaseConfig) {
		t.Fatalf("生产环境应在连接前拒绝关闭 TLS，实际错误 %v", err)
	}
	for _, params := range []any{map[string]string{"tls": "true"}, map[string]any{"TLS": "true", "tlsInsecure": "false"}} {
		if err := ValidateMongoProductionTLS(params); err != nil {
			t.Fatalf("合法的发布参数 %v 被拒绝，错误 %v", params, err)
		}
	}
	for _, params := range []any{true, map[string]any{"tls": "false"}, map[string]string{"tls": "true", "ssl": "true"}, map[string]string{" tls": "true"}, map[string]string{"tlsInsecure": "true"}} {
		if err := ValidateMongoProductionTLS(params); !errors.Is(err, db.ErrInvalidDatabaseConfig) {
			t.Fatalf("非法的发布参数 %v 返回错误 %v", params, err)
		}
	}
}
