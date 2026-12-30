package logconfig

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strings"

	"github.com/zhuhanxin0308/thinkgo/v3/log"
	logDriver "github.com/zhuhanxin0308/thinkgo/v3/log/driver"
)

func validateThinkPHPLogChannelOptions(config map[string]interface{}) error {
	for _, name := range []string{"single", "json", "close", "realtime_write"} {
		if raw, exists := config[name]; exists {
			value, ok := raw.(bool)
			if !ok {
				return invalidLogConfigValueError(name, raw)
			}
			if value {
				return fmt.Errorf("日志配置 %s=true 尚无等价的文件驱动实现", name)
			}
		}
	}
	if raw, exists := config["apart_level"]; exists {
		levels, err := Levels(raw)
		if err != nil {
			return err
		}
		if len(levels) > 0 {
			return fmt.Errorf("日志配置 apart_level 尚无等价的分级文件实现")
		}
	}
	if raw, exists := config["processor"]; exists && raw != nil {
		return fmt.Errorf("日志配置 processor 必须在 Go 服务代码中注册，JSON 默认值只能为 null")
	}
	if raw, exists := config["format"]; exists {
		format, ok := raw.(string)
		if !ok || format == "" {
			return invalidLogConfigValueError("format", raw)
		}
		if format != "[%s][%s] %s" {
			return fmt.Errorf("日志配置 format %q 尚无等价的文件驱动实现", format)
		}
	}
	return nil
}

// readLogOverflowPolicy 解析日志队列溢出策略；缺省值保持同步写入兼容行为。
func readLogOverflowPolicy(config map[string]interface{}) (log.OverflowPolicy, error) {
	raw, exists := config["overflow_policy"]
	if !exists || raw == nil {
		return log.OverflowSync, nil
	}
	value, ok := raw.(string)
	if !ok {
		return log.OverflowSync, fmt.Errorf("%w: 日志配置 overflow_policy 的类型无效: %T", log.ErrInvalidOverflowPolicy, raw)
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "sync":
		return log.OverflowSync, nil
	case "drop":
		return log.OverflowDrop, nil
	default:
		return log.OverflowSync, fmt.Errorf("%w: 日志配置 overflow_policy 的值无效: %q", log.ErrInvalidOverflowPolicy, value)
	}
}

func readLogFileOptions(config map[string]interface{}) (logDriver.FileOptions, error) {
	maxFileSize, err := readLogInteger(config, "max_file_size")
	if err != nil {
		return logDriver.FileOptions{}, err
	}
	retentionDays, err := readLogInteger(config, "retention_days")
	if err != nil {
		return logDriver.FileOptions{}, err
	}
	maxFiles, err := readLogInteger(config, "max_files")
	if err != nil {
		return logDriver.FileOptions{}, err
	}
	maxTotalSize, err := readLogInteger(config, "max_total_size")
	if err != nil {
		return logDriver.FileOptions{}, err
	}
	if retentionDays < 0 || retentionDays > int64(math.MaxInt) {
		return logDriver.FileOptions{}, fmt.Errorf("日志配置 retention_days 超出平台非负整数范围: %d", retentionDays)
	}
	if maxFiles < 0 || maxFiles > int64(math.MaxInt) {
		return logDriver.FileOptions{}, fmt.Errorf("日志配置 max_files 超出平台非负整数范围: %d", maxFiles)
	}
	return logDriver.FileOptions{
		MaxFileSize:   maxFileSize,
		RetentionDays: int(retentionDays),
		MaxFiles:      int(maxFiles),
		MaxTotalSize:  maxTotalSize,
	}, nil
}

func readLogInteger(config map[string]interface{}, key string) (int64, error) {
	raw, exists := config[key]
	if !exists || raw == nil {
		return 0, nil
	}
	if number, ok := raw.(json.Number); ok {
		value, err := number.Int64()
		if err != nil {
			return 0, fmt.Errorf("日志配置 %s 必须为整数: %w", key, err)
		}
		return value, nil
	}

	value := reflect.ValueOf(raw)
	switch value.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return value.Int(), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		unsigned := value.Uint()
		if unsigned > math.MaxInt64 {
			return 0, fmt.Errorf("日志配置 %s 超出 int64 范围", key)
		}
		return int64(unsigned), nil
	case reflect.Float32, reflect.Float64:
		floating := value.Float()
		if math.IsNaN(floating) || math.IsInf(floating, 0) || math.Trunc(floating) != floating || floating > math.MaxInt64 || floating < math.MinInt64 {
			return 0, fmt.Errorf("日志配置 %s 必须是 int64 范围内的整数", key)
		}
		return int64(floating), nil
	default:
		return 0, invalidLogConfigValueError(key, raw)
	}
}

func invalidLogConfigValueError(key string, value interface{}) error {
	return fmt.Errorf("日志配置 %s 的值无效: %T", key, value)
}
