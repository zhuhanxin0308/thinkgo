package logconfig

import "strings"

// Levels 校验并规范化全局或通道级日志级别。
func Levels(raw interface{}) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	var values []interface{}
	switch typed := raw.(type) {
	case []interface{}:
		values = typed
	case []string:
		values = make([]interface{}, len(typed))
		for index, value := range typed {
			values[index] = value
		}
	default:
		return nil, invalidLogConfigValueError("level", raw)
	}
	levels := make([]string, 0, len(values))
	for _, rawLevel := range values {
		level, ok := rawLevel.(string)
		if !ok || strings.TrimSpace(level) == "" {
			return nil, invalidLogConfigValueError("level", rawLevel)
		}
		levels = append(levels, strings.ToLower(strings.TrimSpace(level)))
	}
	return levels, nil
}
