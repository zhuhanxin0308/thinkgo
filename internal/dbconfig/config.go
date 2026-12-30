// Package dbconfig 统一解析启动连接、发布检查和结构缓存使用的数据库配置。
package dbconfig

import (
	"fmt"
	"sort"
	"strings"

	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/configjson"
)

// Parse 先校验单个连接，再应用全局默认值。只有生产环境实际建连前才检查 MongoDB TLS。
func Parse(global, connection map[string]any, production bool) (db.Config, error) {
	cfg, err := readDatabaseConfig(connection)
	if err != nil {
		return db.Config{}, err
	}
	if err := applyThinkPHPDatabaseDefaults(global, &cfg); err != nil {
		return db.Config{}, err
	}
	if production && strings.EqualFold(strings.TrimSpace(cfg.Type), "mongo") {
		if err := validateMongoProductionTLS(cfg.Params); err != nil {
			return db.Config{}, err
		}
	}
	applyDatabaseFallbacks(&cfg)
	// 全局配置可能覆盖已校验的时间字段，建连与结构缓存都只能使用合法的最终配置。
	if err := cfg.Validate(); err != nil {
		return db.Config{}, err
	}
	return cfg, nil
}

// DefaultConnection 校验顶层数据库配置和默认连接名称。
func DefaultConnection(config map[string]interface{}) (string, error) {
	if len(config) == 0 {
		return "", fmt.Errorf("%w: database 配置不能为空", db.ErrInvalidDatabaseConfig)
	}
	keys := make([]string, 0, len(config))
	for key := range config {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if key != "default" && key != "connections" && key != "time_query_rule" &&
			key != "auto_timestamp" && key != "datetime_format" && key != "datetime_field" {
			return "", fmt.Errorf("%w: database 包含未知字段 %q", db.ErrInvalidDatabaseConfig, key)
		}
	}
	value, exists := config["default"]
	defaultConnection, ok := value.(string)
	if !exists || !ok || strings.TrimSpace(defaultConnection) != defaultConnection || defaultConnection == "" {
		return "", fmt.Errorf("%w: database.default 必须是非空字符串", db.ErrInvalidDatabaseConfig)
	}
	if err := db.ValidateConnectionName(defaultConnection); err != nil {
		return "", err
	}
	return defaultConnection, nil
}

func readDatabaseConfig(connConfig map[string]interface{}) (db.Config, error) {
	allowedFields := map[string]bool{
		"type": true, "hostname": true, "hostport": true, "database": true,
		"username": true, "password": true, "charset": true, "prefix": true,
		"debug": true, "auto_timestamp": true, "create_time_field": true,
		"update_time_field": true, "timestamp_value_type": true,
		"max_open_conns": true, "max_idle_conns": true, "max_open_conns_limit": true,
		"conn_max_lifetime_seconds": true, "conn_max_idle_time_seconds": true,
		"params": true, "deploy": true, "rw_separate": true, "master_num": true,
		"slave_no": true, "fields_strict": true, "break_reconnect": true,
		"trigger_sql": true, "fields_cache": true,
	}
	keys := make([]string, 0, len(connConfig))
	for key := range connConfig {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if !allowedFields[key] {
			return db.Config{}, fmt.Errorf("%w: 未知数据库配置字段 %q", db.ErrInvalidDatabaseConfig, key)
		}
	}

	configuration := db.Config{}
	stringFields := []struct {
		name   string
		target *string
	}{
		{name: "type", target: &configuration.Type},
		{name: "hostname", target: &configuration.Hostname},
		{name: "hostport", target: &configuration.Hostport},
		{name: "database", target: &configuration.Database},
		{name: "username", target: &configuration.Username},
		{name: "password", target: &configuration.Password},
		{name: "charset", target: &configuration.Charset},
		{name: "prefix", target: &configuration.Prefix},
		{name: "create_time_field", target: &configuration.CreateTimeField},
		{name: "update_time_field", target: &configuration.UpdateTimeField},
		{name: "timestamp_value_type", target: &configuration.TimestampValueType},
	}
	for _, field := range stringFields {
		value, exists := connConfig[field.name]
		if !exists {
			continue
		}
		text, ok := value.(string)
		if !ok {
			return db.Config{}, fmt.Errorf("%w: %s 必须是字符串", db.ErrInvalidDatabaseConfig, field.name)
		}
		*field.target = text
	}
	booleanFields := []struct {
		name   string
		target *bool
	}{
		{name: "debug", target: &configuration.Debug},
		{name: "auto_timestamp", target: &configuration.AutoTimestamp},
		{name: "trigger_sql", target: &configuration.TriggerSQL},
		{name: "fields_cache", target: &configuration.FieldsCache},
	}
	for _, field := range booleanFields {
		value, exists := connConfig[field.name]
		if !exists {
			continue
		}
		boolean, ok := value.(bool)
		if !ok {
			return db.Config{}, fmt.Errorf("%w: %s 必须是布尔值", db.ErrInvalidDatabaseConfig, field.name)
		}
		*field.target = boolean
	}
	integerFields := []struct {
		name   string
		target *int
	}{
		{name: "max_open_conns", target: &configuration.MaxOpenConns},
		{name: "max_open_conns_limit", target: &configuration.MaxOpenConnsLimit},
		{name: "max_idle_conns", target: &configuration.MaxIdleConns},
		{name: "conn_max_lifetime_seconds", target: &configuration.ConnMaxLifetimeSeconds},
		{name: "conn_max_idle_time_seconds", target: &configuration.ConnMaxIdleTimeSeconds},
	}
	for _, field := range integerFields {
		value, exists := connConfig[field.name]
		if !exists {
			continue
		}
		parsed, err := configjson.NonNegativeInt(value)
		if err != nil {
			return db.Config{}, fmt.Errorf("%w: %s: %w", db.ErrInvalidDatabaseConfig, field.name, err)
		}
		*field.target = parsed
	}
	params, err := readDatabaseParams(connConfig["params"])
	if err != nil {
		return db.Config{}, err
	}
	configuration.Params = params
	if err := validateThinkPHPConnectionOptions(connConfig); err != nil {
		return db.Config{}, err
	}
	applyDatabaseFallbacks(&configuration)
	if err := configuration.Validate(); err != nil {
		return db.Config{}, err
	}
	return configuration, nil
}

func validateThinkPHPConnectionOptions(config map[string]interface{}) error {
	for _, field := range []string{"rw_separate", "break_reconnect"} {
		if raw, exists := config[field]; exists {
			value, ok := raw.(bool)
			if !ok {
				return fmt.Errorf("%w: %s 必须是布尔值", db.ErrInvalidDatabaseConfig, field)
			}
			if value {
				return fmt.Errorf("%w: %s=true 需要分布式连接能力，当前连接器未实现", db.ErrInvalidDatabaseConfig, field)
			}
		}
	}
	if raw, exists := config["fields_strict"]; exists {
		value, ok := raw.(bool)
		if !ok {
			return fmt.Errorf("%w: fields_strict 必须是布尔值", db.ErrInvalidDatabaseConfig)
		}
		if !value {
			return fmt.Errorf("%w: fields_strict=false 尚无等价的字段过滤实现", db.ErrInvalidDatabaseConfig)
		}
	}
	if raw, exists := config["deploy"]; exists {
		value, err := configjson.NonNegativeInt(raw)
		if err != nil || value != 0 {
			return fmt.Errorf("%w: deploy 当前仅支持 ThinkPHP 默认值 0", db.ErrInvalidDatabaseConfig)
		}
	}
	if raw, exists := config["master_num"]; exists {
		value, err := configjson.NonNegativeInt(raw)
		if err != nil || value != 1 {
			return fmt.Errorf("%w: master_num 当前仅支持集中式默认值 1", db.ErrInvalidDatabaseConfig)
		}
	}
	if raw, exists := config["slave_no"]; exists {
		value, ok := raw.(string)
		if !ok || value != "" {
			return fmt.Errorf("%w: slave_no 在集中式连接中必须为空字符串", db.ErrInvalidDatabaseConfig)
		}
	}
	return nil
}

// readDatabaseParams 要求连接参数显式使用字符串，同时兼容 JSON 对象与代码注入的 map[string]string。
func readDatabaseParams(raw interface{}) (map[string]string, error) {
	if raw == nil {
		return nil, nil
	}
	if typedParams, ok := raw.(map[string]string); ok {
		if len(typedParams) == 0 {
			return nil, nil
		}
		params := make(map[string]string, len(typedParams))
		keys := make([]string, 0, len(typedParams))
		for key := range typedParams {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if strings.TrimSpace(key) == "" {
				return nil, fmt.Errorf("%w: params 包含空键", db.ErrInvalidDatabaseConfig)
			}
			params[key] = typedParams[key]
		}
		return params, nil
	}
	rawParams, ok := raw.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("%w: params 必须是对象", db.ErrInvalidDatabaseConfig)
	}
	if len(rawParams) == 0 {
		return nil, nil
	}

	params := make(map[string]string, len(rawParams))
	keys := make([]string, 0, len(rawParams))
	for key := range rawParams {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if strings.TrimSpace(key) == "" {
			return nil, fmt.Errorf("%w: params 包含空键", db.ErrInvalidDatabaseConfig)
		}
		value, ok := rawParams[key].(string)
		if !ok {
			return nil, fmt.Errorf("%w: params.%s 必须是字符串", db.ErrInvalidDatabaseConfig, key)
		}
		params[key] = value
	}
	return params, nil
}
