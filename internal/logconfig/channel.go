// Package logconfig 校验应用日志配置，构建独立的日志通道。
package logconfig

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/log"
	logDriver "github.com/zhuhanxin0308/thinkgo/v3/log/driver"
)

// Factory 提供当前应用的路径、时区与通道默认级别。
type Factory struct {
	DefaultPath  string
	ResolvePath  func(string) (string, error) // 显式指定非空日志目录时必需。
	Location     *time.Location
	GlobalLevels []string
}

// Channel 严格解析单个日志通道，配置错误在启动阶段立即返回。
func (factory Factory) Channel(channelConfig map[string]interface{}, addConsole bool) (*log.Log, error) {
	allowedFields := map[string]struct{}{
		"type": {}, "level": {}, "path": {}, "overflow_policy": {},
		"max_file_size": {}, "retention_days": {}, "max_files": {},
		"max_total_size": {},
		"single":         {}, "apart_level": {}, "json": {}, "processor": {},
		"close": {}, "format": {}, "realtime_write": {},
	}
	unknownFields := make([]string, 0)
	for key := range channelConfig {
		if _, exists := allowedFields[key]; !exists {
			unknownFields = append(unknownFields, key)
		}
	}
	if len(unknownFields) > 0 {
		sort.Strings(unknownFields)
		return nil, fmt.Errorf("日志通道包含未知配置字段: %s", strings.Join(unknownFields, ", "))
	}

	driverType := "file"
	if value, exists := channelConfig["type"]; exists {
		typed, ok := value.(string)
		if !ok || strings.TrimSpace(typed) == "" {
			return nil, invalidLogConfigValueError("type", value)
		}
		driverType = strings.ToLower(strings.TrimSpace(typed))
	}
	if driverType != "file" {
		return nil, fmt.Errorf("不支持的日志驱动类型 %q", driverType)
	}
	if err := validateThinkPHPLogChannelOptions(channelConfig); err != nil {
		return nil, err
	}

	levels, err := Levels(channelConfig["level"])
	if err != nil {
		return nil, err
	}
	overflowPolicy, err := readLogOverflowPolicy(channelConfig)
	if err != nil {
		return nil, err
	}
	path := factory.DefaultPath
	if value, exists := channelConfig["path"]; exists {
		typed, ok := value.(string)
		if !ok {
			return nil, invalidLogConfigValueError("path", value)
		}
		if configured := strings.TrimSpace(typed); configured != "" {
			if factory.ResolvePath == nil {
				return nil, fmt.Errorf("日志通道指定了 path 但缺少路径解析器")
			}
			path, err = factory.ResolvePath(configured)
			if err != nil {
				return nil, fmt.Errorf("解析日志路径失败: %w", err)
			}
		}
	}

	options, err := readLogFileOptions(channelConfig)
	if err != nil {
		return nil, err
	}
	fileDriver, err := logDriver.NewFileWithOptions(path, options)
	if err != nil {
		return nil, err
	}
	logger := log.NewLog(fileDriver)
	logger.SetLocation(factory.Location)
	if addConsole {
		if err := logger.AddDriver(logDriver.NewConsole()); err != nil {
			_ = logger.Close()
			return nil, fmt.Errorf("添加控制台日志驱动失败: %w", err)
		}
		logger.SetCallerEnabled(true)
	}
	// 仅未显式设置级别的通道继承顶层配置。
	if len(levels) == 0 {
		levels = factory.GlobalLevels
	}
	logger.SetLevels(levels)
	if err := logger.SetOverflowPolicy(overflowPolicy); err != nil {
		_ = logger.Close()
		return nil, fmt.Errorf("设置日志溢出策略失败: %w", err)
	}
	return logger, nil
}
