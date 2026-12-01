package log

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/redact"
)

const (
	logRedactedPlaceholder = "[REDACTED]"
	logCircularPlaceholder = "[CIRCULAR]"
	logUnsupportedValue    = "[UNSUPPORTED]"
)

var timeType = reflect.TypeOf(time.Time{})

var logKeyNormalizer = strings.NewReplacer("-", "_", ".", "_", ":", "_", "/", "_")

var sensitiveLogKeyParts = [...]string{
	"authorization",
	"cookie",
	"password",
	"passwd",
	"secret",
	"session",
	"token",
	"api_key",
	"apikey",
	"refresh_token",
	"private_key",
	"privatekey",
	"signing_key",
	"signingkey",
	"encryption_key",
	"encryptionkey",
	"access_key",
	"accesskey",
	"client_secret",
	"clientsecret",
}

type logReference struct {
	typeOf  reflect.Type
	pointer uintptr
	length  int
}

// cloneContext 为驱动复制已脱敏的树，输入已经不包含指针、循环或任意用户类型。
func cloneContext(ctx map[string]interface{}) map[string]interface{} {
	if ctx == nil {
		return nil
	}
	cloned := make(map[string]interface{}, len(ctx))
	for key, value := range ctx {
		cloned[key] = cloneSanitizedLogValue(value)
	}
	return cloned
}

func cloneSanitizedLogValue(value interface{}) interface{} {
	switch value := value.(type) {
	case map[string]interface{}:
		return cloneContext(value)
	case []interface{}:
		cloned := make([]interface{}, len(value))
		for index, item := range value {
			cloned[index] = cloneSanitizedLogValue(item)
		}
		return cloned
	default:
		return value
	}
}

func newLogReference(value reflect.Value) logReference {
	reference := logReference{typeOf: value.Type(), pointer: value.Pointer()}
	if value.Kind() == reflect.Slice {
		reference.length = value.Len()
	}
	return reference
}

// sanitizeLogContext 将所有可序列化结构转换为安全副本，并按字段名递归脱敏。
func sanitizeLogContext(ctx map[string]interface{}) map[string]interface{} {
	budget := logContextBudget{nodes: maxLogContextNodes, bytes: maxLogContextBytes}
	sanitized, ok := sanitizeLogReflectValue(reflect.ValueOf(ctx), "", make(map[logReference]int), &budget, 0).(map[string]interface{})
	if budget.exhausted {
		// 整体替换保证 map 迭代顺序不会决定哪些业务字段偶然保留下来。
		return map[string]interface{}{"log_context": logTruncatedPlaceholder}
	}
	if !ok {
		return nil
	}
	return sanitized
}

func sanitizeLogReflectValue(value reflect.Value, key string, visiting map[logReference]int, budget *logContextBudget, depth int) interface{} {
	if !budget.visit(depth) {
		return logTruncatedPlaceholder
	}
	if isSensitiveLogKey(key) {
		return logRedactedPlaceholder
	}
	if !value.IsValid() {
		return nil
	}
	if value.Kind() == reflect.Interface {
		if value.IsNil() {
			return nil
		}
		return sanitizeLogReflectValue(value.Elem(), key, visiting, budget, depth+1)
	}

	if isLogReferenceKind(value.Kind()) {
		if value.IsNil() {
			return nil
		}
		reference := newLogReference(value)
		if visiting[reference] > 0 {
			return logCircularPlaceholder
		}
		visiting[reference]++
		defer func() {
			visiting[reference]--
			if visiting[reference] == 0 {
				delete(visiting, reference)
			}
		}()
	}

	switch value.Kind() {
	case reflect.Pointer:
		return sanitizeLogReflectValue(value.Elem(), key, visiting, budget, depth+1)
	case reflect.Map:
		if !budget.collection(value.Len()) {
			return logTruncatedPlaceholder
		}
		sanitized := make(map[string]interface{}, value.Len())
		iterator := value.MapRange()
		var unnamed []any
		for iterator.Next() {
			innerKey, represented := logMapKey(iterator.Key())
			if represented && !budget.text(innerKey) {
				return logTruncatedPlaceholder
			}
			item := sanitizeLogReflectValue(iterator.Value(), innerKey, visiting, budget, depth+1)
			if budget.exhausted {
				return logTruncatedPlaceholder
			}
			if _, exists := sanitized[innerKey]; represented && !exists {
				sanitized[innerKey] = item
			} else {
				unnamed = append(unnamed, item)
			}
		}
		// 合法的文字键全部就位后再命名其余值，不受映射迭代次序影响。
		for index, next := 0, 0; index < len(unnamed); next++ {
			name := logUnsupportedValue + "_" + strconv.Itoa(next)
			if _, exists := sanitized[name]; exists {
				continue
			}
			if !budget.text(name) {
				return logTruncatedPlaceholder
			}
			sanitized[name] = unnamed[index]
			index++
		}
		return sanitized
	case reflect.Slice, reflect.Array:
		if !budget.collection(value.Len()) {
			return logTruncatedPlaceholder
		}
		sanitized := make([]interface{}, value.Len())
		for index := 0; index < value.Len(); index++ {
			sanitized[index] = sanitizeLogReflectValue(value.Index(index), key, visiting, budget, depth+1)
			if budget.exhausted {
				return logTruncatedPlaceholder
			}
		}
		return sanitized
	case reflect.Struct:
		if value.Type() == timeType && value.CanInterface() {
			timestamp := value.Interface().(time.Time)
			if _, err := timestamp.MarshalJSON(); err != nil {
				return logUnsupportedValue
			}
			return timestamp
		}
		return sanitizeLogStruct(value, visiting, budget, depth)
	case reflect.Bool:
		return value.Bool()
	case reflect.String:
		text := value.String()
		if !budget.text(text) {
			return logTruncatedPlaceholder
		}
		return text
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if value.Type().PkgPath() == "" {
			return value.Interface()
		}
		return value.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		if value.Type().PkgPath() == "" {
			return value.Interface()
		}
		return value.Uint()
	case reflect.Float32, reflect.Float64:
		floatValue := value.Float()
		if math.IsNaN(floatValue) || math.IsInf(floatValue, 0) {
			return fmt.Sprint(floatValue)
		}
		if value.Type().PkgPath() == "" {
			return value.Interface()
		}
		return floatValue
	case reflect.Invalid:
		return nil
	default:
		return logUnsupportedValue
	}
}

func sanitizeLogStruct(value reflect.Value, visiting map[logReference]int, budget *logContextBudget, depth int) map[string]interface{} {
	typeOf := value.Type()
	sanitized := make(map[string]interface{})
	for index := 0; index < value.NumField(); index++ {
		field := typeOf.Field(index)
		if field.PkgPath != "" {
			continue
		}
		fieldName, included := logJSONFieldName(field)
		if !included {
			continue
		}
		if !budget.text(fieldName) {
			return nil
		}
		sanitized[fieldName] = sanitizeLogReflectValue(value.Field(index), fieldName, visiting, budget, depth+1)
		if budget.exhausted {
			return nil
		}
	}
	return sanitized
}

func logJSONFieldName(field reflect.StructField) (string, bool) {
	tag := field.Tag.Get("json")
	name, _, _ := strings.Cut(tag, ",")
	if name == "-" {
		return "", false
	}
	if name == "" {
		name = field.Name
	}
	return name, true
}

func logMapKey(value reflect.Value) (string, bool) {
	// 混合映射只把真正的文字键作为字段名，保留原有非文字键的占位规则。
	if value.Kind() == reflect.Interface && !value.IsNil() && value.Elem().Kind() == reflect.String {
		value = value.Elem()
	}
	switch value.Kind() {
	case reflect.String:
		return value.String(), true
	case reflect.Bool:
		return strconv.FormatBool(value.Bool()), true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(value.Int(), 10), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return strconv.FormatUint(value.Uint(), 10), true
	default:
		return "", false
	}
}

func isLogReferenceKind(kind reflect.Kind) bool {
	return kind == reflect.Pointer || kind == reflect.Map || kind == reflect.Slice
}

func isSensitiveLogKey(key string) bool {
	normalized := strings.ToLower(logKeyNormalizer.Replace(key))
	for _, part := range sensitiveLogKeyParts {
		if strings.Contains(normalized, part) {
			return true
		}
	}
	return redact.CredentialAlias(key)
}

// SanitizeErrorText 脱敏错误文本中的常见凭据键值，供跨包错误日志复用。
// 长凭据只保留前四个字符，短凭据全部隐藏；结构化敏感字段仍使用完整遮蔽。
func SanitizeErrorText(message string) string {
	return sanitizeDriverErrorText(message)
}

// SanitizeErrorTextFully 供公开错误及调试响应使用，不暴露日志策略允许保留的凭据前缀。
func SanitizeErrorTextFully(message string) string {
	return escapeLogLineValue(redactErrorCredentialsWithMask(message, func(value string) string {
		if value == "" {
			return value
		}
		return logRedactedPlaceholder
	}))
}

// sanitizeDriverErrorText 防止驱动错误通过兜底通道注入换行或泄露常见凭据。
func sanitizeDriverErrorText(message string) string {
	return escapeLogLineValue(redactErrorCredentials(message))
}

func escapeLogLineValue(value string) string {
	var escaped strings.Builder
	start := 0
	for index, character := range value {
		if !unicode.IsControl(character) && character != '\u2028' && character != '\u2029' {
			continue
		}
		escaped.WriteString(value[start:index])
		switch character {
		case '\r':
			escaped.WriteString(`\r`)
		case '\n':
			escaped.WriteString(`\n`)
		case '\t':
			escaped.WriteString(`\t`)
		default:
			// 统一用 JSON 兼容的 Unicode 转义，保证上下文仍可解析。
			fmt.Fprintf(&escaped, `\u%04x`, character)
		}
		start = index + utf8.RuneLen(character)
	}
	if start == 0 {
		return value
	}
	escaped.WriteString(value[start:])
	return escaped.String()
}

// marshalSanitizedContext 始终返回合法 JSON，避免异常值让整条上下文静默丢失。
func marshalSanitizedContext(ctx map[string]interface{}) string {
	encoded, err := json.Marshal(sanitizeLogContext(ctx))
	if err != nil {
		return `{"log_context":"[UNSERIALIZABLE]"}`
	}
	return escapeLogLineValue(string(encoded))
}
