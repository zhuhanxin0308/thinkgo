package dbconfig

import (
	"fmt"
	"strings"

	"github.com/zhuhanxin0308/thinkgo/v3/db"
)

func applyThinkPHPDatabaseDefaults(config map[string]interface{}, target *db.Config) error {
	if target == nil {
		return fmt.Errorf("%w: 数据库连接配置不能为空", db.ErrInvalidDatabaseConfig)
	}
	if rawRules, exists := config["time_query_rule"]; exists {
		rules, ok := rawRules.(map[string]interface{})
		if !ok || len(rules) != 0 {
			return fmt.Errorf("%w: time_query_rule 的 Go 配置当前仅支持默认空对象", db.ErrInvalidDatabaseConfig)
		}
	}
	if rawFormat, exists := config["datetime_format"]; exists {
		format, ok := rawFormat.(string)
		if !ok || format != "Y-m-d H:i:s" {
			return fmt.Errorf("%w: datetime_format 当前仅支持 ThinkPHP 默认值 Y-m-d H:i:s", db.ErrInvalidDatabaseConfig)
		}
	}
	if rawTimestamp, exists := config["auto_timestamp"]; exists {
		switch value := rawTimestamp.(type) {
		case bool:
			target.AutoTimestamp = value
		case string:
			value = strings.ToLower(strings.TrimSpace(value))
			switch value {
			case "int", "timestamp", "datetime", "date":
				target.AutoTimestamp = true
				target.TimestampValueType = value
			default:
				return fmt.Errorf("%w: auto_timestamp 类型 %q 非法", db.ErrInvalidDatabaseConfig, value)
			}
		default:
			return fmt.Errorf("%w: auto_timestamp 必须是布尔值或时间字段类型", db.ErrInvalidDatabaseConfig)
		}
	}
	if rawFields, exists := config["datetime_field"]; exists {
		fields, ok := rawFields.(string)
		if !ok {
			return fmt.Errorf("%w: datetime_field 必须是字符串", db.ErrInvalidDatabaseConfig)
		}
		if fields != "" {
			parts := strings.Split(fields, ",")
			if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
				return fmt.Errorf("%w: datetime_field 必须使用 create_time,update_time 格式", db.ErrInvalidDatabaseConfig)
			}
			target.CreateTimeField = strings.TrimSpace(parts[0])
			target.UpdateTimeField = strings.TrimSpace(parts[1])
		}
	}
	return nil
}

func applyDatabaseFallbacks(dbConfig *db.Config) {
	if dbConfig.TimestampValueType == "" {
		dbConfig.TimestampValueType = db.TimestampValueTypeUnix
	}
}
