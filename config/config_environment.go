package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/configjson"
)

var (
	// ErrConfigEnvironmentType 表示环境变量值无法转换为默认配置声明的类型。
	ErrConfigEnvironmentType = errors.New("config environment value has invalid type")
	// ErrConfigEnvironmentCollision 表示多个配置路径映射到了同一个环境变量名。
	ErrConfigEnvironmentCollision = errors.New("config environment path collision")
	// ErrConfigEnvironmentConflict 表示查询外部来源期间配置发生变化，调用方可重新应用。
	ErrConfigEnvironmentConflict = errors.New("config changed during environment lookup")
)

// ConfigEnvironmentValueError 描述环境变量与已声明配置类型不兼容的结构化上下文。
// 错误只记录变量名、配置路径和期望类型，绝不保存可能包含凭据的原始值。
type ConfigEnvironmentValueError struct {
	EnvironmentName string
	Path            string
	Expected        string
}

// Error 返回适合日志和 CLI 展示的脱敏错误。
func (err *ConfigEnvironmentValueError) Error() string {
	if err == nil {
		return ErrConfigEnvironmentType.Error()
	}
	location := err.Path
	if err.EnvironmentName != "" {
		location = fmt.Sprintf("%s maps to %s", err.EnvironmentName, err.Path)
	}
	if err.Expected == "" {
		return fmt.Sprintf("%s: %s", ErrConfigEnvironmentType, location)
	}
	return fmt.Sprintf("%s: %s; expected %s", ErrConfigEnvironmentType, location, err.Expected)
}

// Unwrap 保留 errors.Is 对 ErrConfigEnvironmentType 的兼容语义。
func (err *ConfigEnvironmentValueError) Unwrap() error {
	return ErrConfigEnvironmentType
}

// EnvironmentSource 提供统一环境变量查询能力，屏蔽系统环境与文件来源差异。
type EnvironmentSource interface {
	Lookup(name string) (string, bool)
}

// configEnvironmentBinding 保存环境键与配置叶子节点之间的确定映射。
type configEnvironmentBinding struct {
	path      string
	container map[string]interface{}
	key       string
	prototype interface{}
}

// ApplyEnvironment 按“完整配置点路径转大写下划线”的规则原子覆盖已声明配置。
// 查询期间若配置被其他写入修改，返回 ErrConfigEnvironmentConflict，且不提交任何覆盖。
func (c *Config) ApplyEnvironment(source EnvironmentSource) error {
	if c == nil || isNilEnvironmentSource(source) {
		return nil
	}

	bindings := make(map[string][]configEnvironmentBinding)
	c.lock.RLock()
	collectConfigEnvironmentBindings(c.config, nil, bindings)
	revision := c.revision
	c.lock.RUnlock()

	environmentNames := make([]string, 0, len(bindings))
	for name := range bindings {
		environmentNames = append(environmentNames, name)
	}
	sort.Strings(environmentNames)

	// 解锁后只用声明类型及数字原型解释输入；原容器只在版本一致的提交锁内访问。
	type environmentUpdate struct {
		binding configEnvironmentBinding
		value   any
	}
	var updates []environmentUpdate
	for _, environmentName := range environmentNames {
		lookupName := environmentName
		raw, exists := source.Lookup(environmentName)
		if !exists {
			if fallbackName, hasFallback := standardConfigEnvironmentFallback(environmentName, bindings); hasFallback {
				if fallbackRaw, fallbackExists := source.Lookup(fallbackName); fallbackExists {
					raw = fallbackRaw
					exists = true
					lookupName = fallbackName
				}
			}
		}
		if !exists {
			continue
		}
		candidates := bindings[environmentName]
		if len(candidates) != 1 {
			paths := make([]string, 0, len(candidates))
			for _, candidate := range candidates {
				paths = append(paths, candidate.path)
			}
			sort.Strings(paths)
			return fmt.Errorf("%w: %s maps to %s", ErrConfigEnvironmentCollision, environmentName, strings.Join(paths, ", "))
		}

		binding := candidates[0]
		value, err := binding.parseValue(raw)
		if err != nil {
			return attachConfigEnvironmentName(lookupName, err)
		}
		updates = append(updates, environmentUpdate{binding, value})
	}

	if len(updates) != 0 {
		c.lock.Lock()
		defer c.lock.Unlock()
		if c.revision != revision {
			return ErrConfigEnvironmentConflict
		}
		for _, update := range updates {
			update.binding.container[update.binding.key] = update.value
		}
		c.invalidateLookupCacheLocked()
	}
	return nil
}

// collectConfigEnvironmentBindings 绑定声明过的叶子节点；空对象作为显式动态配置节点可整体覆盖。
func collectConfigEnvironmentBindings(current map[string]interface{}, prefix []string, bindings map[string][]configEnvironmentBinding) {
	// 查询顺序由最终环境键统一排序，持读锁收集声明时无需逐层排序。
	for key, value := range current {
		pathParts := appendConfigPath(prefix, key)
		if nested, ok := value.(map[string]interface{}); ok {
			if len(nested) == 0 && len(prefix) > 0 {
				addConfigEnvironmentBinding(bindings, pathParts, current, key, value)
			}
			collectConfigEnvironmentBindings(nested, pathParts, bindings)
			continue
		}
		addConfigEnvironmentBinding(bindings, pathParts, current, key, value)
	}
}

func addConfigEnvironmentBinding(bindings map[string][]configEnvironmentBinding, pathParts []string, container map[string]interface{}, key string, prototype interface{}) {
	path := strings.Join(pathParts, ".")
	environmentName := strings.ToUpper(strings.ReplaceAll(path, ".", "_"))
	bindings[environmentName] = append(bindings[environmentName], configEnvironmentBinding{
		path: path, container: container, key: key, prototype: prototype,
	})
}

func standardConfigEnvironmentFallback(environmentName string, bindings map[string][]configEnvironmentBinding) (string, bool) {
	switch environmentName {
	case "APP_APP_ENV":
		if len(bindings["APP_APP_ENV"]) == 1 && bindings["APP_APP_ENV"][0].path == "app.app_env" && len(bindings["APP_ENV"]) == 0 {
			return "APP_ENV", true
		}
	case "APP_APP_DEBUG":
		if len(bindings["APP_APP_DEBUG"]) == 1 && bindings["APP_APP_DEBUG"][0].path == "app.app_debug" && len(bindings["APP_DEBUG"]) == 0 {
			return "APP_DEBUG", true
		}
	}
	return "", false
}

func appendConfigPath(prefix []string, key string) []string {
	result := make([]string, len(prefix)+1)
	copy(result, prefix)
	result[len(prefix)] = key
	return result
}

// parseValue 根据配置叶子的声明类型解析环境文本。
func (binding configEnvironmentBinding) parseValue(raw string) (interface{}, error) {
	path, prototype := binding.path, binding.prototype
	switch typedPrototype := prototype.(type) {
	case string:
		return raw, nil
	case bool:
		return parseConfigEnvironmentBool(path, raw, "boolean")
	case json.Number:
		return binding.parseNumber(raw, typedPrototype)
	case nil:
		return parseConfigEnvironmentNil(raw), nil
	case []interface{}:
		return parseConfigEnvironmentJSONArray(path, raw)
	case map[string]interface{}:
		return parseConfigEnvironmentJSONObject(path, raw)
	}

	typeOf := reflect.TypeOf(prototype)
	if typeOf == nil {
		return raw, nil
	}
	switch typeOf.Kind() {
	case reflect.String:
		return reflect.ValueOf(raw).Convert(typeOf).Interface(), nil
	case reflect.Bool:
		parsed, err := parseConfigEnvironmentBool(path, raw, typeOf.String())
		if err != nil {
			return nil, err
		}
		return reflect.ValueOf(parsed).Convert(typeOf).Interface(), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, typeOf.Bits())
		if err != nil {
			return nil, configEnvironmentTypeError(path, typeOf.String())
		}
		result := reflect.New(typeOf).Elem()
		result.SetInt(value)
		return result.Interface(), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		value, err := strconv.ParseUint(strings.TrimSpace(raw), 10, typeOf.Bits())
		if err != nil {
			return nil, configEnvironmentTypeError(path, typeOf.String())
		}
		result := reflect.New(typeOf).Elem()
		result.SetUint(value)
		return result.Interface(), nil
	case reflect.Float32, reflect.Float64:
		value, err := strconv.ParseFloat(strings.TrimSpace(raw), typeOf.Bits())
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
			return nil, configEnvironmentTypeError(path, typeOf.String())
		}
		result := reflect.New(typeOf).Elem()
		result.SetFloat(value)
		return result.Interface(), nil
	case reflect.Slice, reflect.Array, reflect.Map:
		return parseTypedConfigEnvironmentCollection(path, raw, typeOf)
	default:
		return nil, configEnvironmentTypeError(path, typeOf.String())
	}
}

func parseConfigEnvironmentJSONObject(path, raw string) (map[string]interface{}, error) {
	decoded, err := decodeSingleEnvironmentJSON(raw)
	if err != nil {
		return nil, configEnvironmentTypeError(path, "JSON object")
	}
	values, ok := decoded.(map[string]interface{})
	if !ok {
		return nil, configEnvironmentTypeError(path, "JSON object")
	}
	normalized, err := normalizeConfigInputValue(values, 0, "$"+path)
	if err != nil {
		return nil, configEnvironmentTypeError(path, "JSON object")
	}
	return normalized.(map[string]interface{}), nil
}

func parseConfigEnvironmentBool(path, raw, expected string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1", "on":
		return true, nil
	case "false", "0", "off":
		return false, nil
	default:
		return false, configEnvironmentTypeError(path, expected)
	}
}

func (binding configEnvironmentBinding) parseNumber(raw string, prototype json.Number) (json.Number, error) {
	path := binding.path
	decoded, err := decodeSingleEnvironmentJSON(raw)
	if err != nil {
		return "", configEnvironmentTypeError(path, "number")
	}
	number, ok := decoded.(json.Number)
	if !ok {
		return "", configEnvironmentTypeError(path, "number")
	}
	exactValue, validValue := configExactNumber(number)
	if !validValue {
		return "", configEnvironmentTypeError(path, "bounded JSON number")
	}
	exactPrototype, validPrototype := configExactNumber(prototype)
	if !validPrototype {
		return "", configEnvironmentTypeError(path, "bounded JSON number prototype")
	}
	// 采样率的整值和小数是同一种比例。核对叶名以排除包含字面点号的业务键。
	samplingRatio := path == "telemetry.sample_ratio" && binding.key == "sample_ratio"
	if exactPrototype.IsInt() && !samplingRatio {
		// 覆盖成功后必须仍能由公开整数读取入口无损读取。
		maximum := int64(^uint(0) >> 1)
		if _, validInteger := configRationalToInt(exactValue, -maximum-1, maximum); !validInteger {
			return "", configEnvironmentTypeError(path, "integer")
		}
	}
	return number, nil
}

func parseConfigEnvironmentNil(raw string) interface{} {
	if strings.EqualFold(strings.TrimSpace(raw), "null") {
		return nil
	}
	return raw
}

func parseConfigEnvironmentJSONArray(path, raw string) ([]interface{}, error) {
	decoded, err := decodeSingleEnvironmentJSON(raw)
	if err != nil {
		return nil, configEnvironmentTypeError(path, "JSON array")
	}
	values, ok := decoded.([]interface{})
	if !ok {
		return nil, configEnvironmentTypeError(path, "JSON array")
	}
	normalized, err := normalizeConfigInputValue(values, 0, "$"+path)
	if err != nil {
		return nil, configEnvironmentTypeError(path, "JSON array")
	}
	return normalized.([]interface{}), nil
}

func parseTypedConfigEnvironmentCollection(path, raw string, targetType reflect.Type) (interface{}, error) {
	shape, err := decodeSingleEnvironmentJSON(raw)
	if err != nil {
		return nil, configEnvironmentTypeError(path, targetType.String())
	}
	target := reflect.New(targetType)
	if err := decodeEnvironmentTarget(raw, shape, target); err != nil {
		return nil, configEnvironmentTypeError(path, targetType.String())
	}
	return normalizeConfigInputValue(target.Elem().Interface(), 0, "$"+path)
}

func decodeSingleEnvironmentJSON(raw string) (interface{}, error) {
	return configjson.ReadValue(strings.NewReader(raw))
}

func configEnvironmentTypeError(path, expected string) error {
	return &ConfigEnvironmentValueError{Path: path, Expected: expected}
}

// attachConfigEnvironmentName 将确定的环境变量名绑定到类型错误，保持错误可检查且不引入原值。
func attachConfigEnvironmentName(environmentName string, err error) error {
	var valueErr *ConfigEnvironmentValueError
	if !errors.As(err, &valueErr) {
		return fmt.Errorf("%s: %w", environmentName, err)
	}
	bound := *valueErr
	bound.EnvironmentName = environmentName
	return &bound
}

func isNilEnvironmentSource(source EnvironmentSource) bool {
	if source == nil {
		return true
	}
	value := reflect.ValueOf(source)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Ptr, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}
