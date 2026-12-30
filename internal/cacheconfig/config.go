// Package cacheconfig 校验各个缓存存储的配置并创建应用独占的缓存管理器。
package cacheconfig

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zhuhanxin0308/thinkgo/v3/cache"
	cacheDriver "github.com/zhuhanxin0308/thinkgo/v3/cache/driver"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/apppath"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/configjson"
)

const (
	maxConfiguredCacheStores = 64        // 单应用可配置的缓存存储数量上限。
	defaultStoreAlias        = "default" // 缓存管理器为默认存储保留的别名。
)

var storeNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

type storeSpec struct {
	name             string
	driverType       string
	path             string
	confineToRuntime bool
	maxMemoryEntries int
	memoryBudget     *cacheDriver.MemoryBudget
	redisConfig      map[string]interface{}
	prefix           string
	expire           time.Duration
	tagPrefix        string
}

func parseConfig(basePath, runtimePath string, rawConfig map[string]interface{}) (string, []storeSpec, error) {
	if strings.TrimSpace(basePath) == "" {
		return "", nil, errors.New("缓存配置缺少应用根目录")
	}
	if runtimePath == "" {
		return "", nil, errors.New("缓存配置缺少应用运行目录")
	}
	for key := range rawConfig {
		if key != "default" && key != "stores" {
			return "", nil, fmt.Errorf("缓存配置包含未知字段 %q", key)
		}
	}
	rawDefault, exists := rawConfig["default"]
	defaultStore, valid := rawDefault.(string)
	if !exists || !valid || !validStoreName(defaultStore) {
		return "", nil, errors.New("缓存配置 default 必须是合法的非空 store 名称")
	}
	rawStores, valid := rawConfig["stores"].(map[string]interface{})
	if !valid || len(rawStores) == 0 || len(rawStores) > maxConfiguredCacheStores {
		return "", nil, fmt.Errorf("缓存配置 stores 必须包含 1 至 %d 个对象", maxConfiguredCacheStores)
	}
	if _, exists = rawStores[defaultStore]; !exists {
		return "", nil, fmt.Errorf("默认缓存 store %q 不存在", defaultStore)
	}
	// 默认存储本身允许使用同名别名，其他存储不能占用它。
	if _, exists := rawStores[defaultStoreAlias]; exists && defaultStore != defaultStoreAlias {
		return "", nil, fmt.Errorf("注册缓存 store %q 失败: %w: %s", defaultStoreAlias, cache.ErrCacheStoreExists, defaultStoreAlias)
	}

	names := make([]string, 0, len(rawStores))
	for name := range rawStores {
		names = append(names, name)
	}
	sort.Strings(names)
	specs := make([]storeSpec, 0, len(names))
	for _, name := range names {
		if !validStoreName(name) {
			return "", nil, fmt.Errorf("缓存 store 名称 %q 非法", name)
		}
		storeConfig, ok := rawStores[name].(map[string]interface{})
		if !ok {
			return "", nil, fmt.Errorf("缓存 store %q 的配置必须是对象", name)
		}
		spec, parseErr := parseStore(runtimePath, name, storeConfig)
		if parseErr != nil {
			return "", nil, parseErr
		}
		specs = append(specs, spec)
	}
	if err := validateStoreIsolation(specs); err != nil {
		return "", nil, err
	}
	return defaultStore, specs, nil
}

func parseStore(runtimePath, name string, storeConfig map[string]interface{}) (storeSpec, error) {
	rawType, exists := storeConfig["type"]
	driverType, valid := rawType.(string)
	if !exists || !valid || driverType == "" || strings.TrimSpace(driverType) != driverType {
		return storeSpec{}, fmt.Errorf("缓存 store %q 的 type 必须是非空字符串", name)
	}
	driverType = strings.ToLower(driverType)
	spec := storeSpec{name: name, driverType: driverType, tagPrefix: "tag:"}
	if rawPrefix, exists := storeConfig["prefix"]; exists {
		prefix, ok := rawPrefix.(string)
		if !ok || !utf8.ValidString(prefix) || apppath.ContainsControl(prefix) || len(prefix) > 1024 {
			return storeSpec{}, fmt.Errorf("缓存 store %q 的 prefix 必须是安全字符串", name)
		}
		spec.prefix = prefix
	}
	if rawExpire, exists := storeConfig["expire"]; exists {
		expire, err := configjson.NonNegativeInt(rawExpire)
		if err != nil {
			return storeSpec{}, fmt.Errorf("缓存 store %q 的 expire 必须是非负整数秒: %w", name, err)
		}
		if int64(expire) > int64(cache.MaxCacheTTL/time.Second) {
			return storeSpec{}, fmt.Errorf("缓存 store %q 的 expire 超过最大有效期: %w", name, cache.ErrInvalidCacheTTL)
		}
		spec.expire = time.Duration(expire) * time.Second
	}
	if rawTagPrefix, exists := storeConfig["tag_prefix"]; exists {
		tagPrefix, ok := rawTagPrefix.(string)
		if !ok || tagPrefix == "" || !utf8.ValidString(tagPrefix) || apppath.ContainsControl(tagPrefix) || len(tagPrefix) > 128 {
			return storeSpec{}, fmt.Errorf("缓存 store %q 的 tag_prefix 必须是安全的非空字符串", name)
		}
		spec.tagPrefix = tagPrefix
	}
	if rawSerialize, exists := storeConfig["serialize"]; exists {
		serialize, ok := rawSerialize.([]interface{})
		if !ok || len(serialize) != 0 {
			return storeSpec{}, fmt.Errorf("缓存 store %q 的 serialize 仅支持默认空列表；Go 自定义序列化应通过驱动实现", name)
		}
	}
	switch driverType {
	case "memory":
		if err := rejectUnknownFields(name, storeConfig, "type", "max_entries", "max_value_bytes", "max_bytes", "max_locks", "prefix", "expire", "tag_prefix", "serialize"); err != nil {
			return storeSpec{}, err
		}
		if rawMaxEntries, exists := storeConfig["max_entries"]; exists {
			maxEntries, err := configjson.NonNegativeInt(rawMaxEntries)
			if err != nil {
				return storeSpec{}, fmt.Errorf("内存缓存 store %q 的 max_entries 必须是非负整数: %w", name, err)
			}
			spec.maxMemoryEntries = maxEntries
		}
		_, valueBudget := storeConfig["max_value_bytes"]
		_, totalBudget := storeConfig["max_bytes"]
		_, lockBudget := storeConfig["max_locks"]
		if valueBudget || totalBudget || lockBudget {
			budget := cacheDriver.MemoryBudget{MaxEntries: spec.maxMemoryEntries}
			for _, field := range []string{"max_value_bytes", "max_bytes", "max_locks"} {
				value, err := configjson.NonNegativeInt(storeConfig[field])
				if err != nil || value <= 0 {
					return storeSpec{}, fmt.Errorf("%w: 内存缓存 store %q 的 %s 必须是正整数", cacheDriver.ErrInvalidMemoryBudget, name, field)
				}
				switch field {
				case "max_value_bytes":
					budget.MaxValueBytes = uint64(value)
				case "max_bytes":
					budget.MaxBytes = uint64(value)
				case "max_locks":
					budget.MaxLocks = value
				}
			}
			if budget.MaxEntries <= 0 || budget.MaxBytes < budget.MaxValueBytes {
				return storeSpec{}, cacheDriver.ErrInvalidMemoryBudget
			}
			spec.memoryBudget = &budget
		}
	case "file":
		if err := rejectUnknownFields(name, storeConfig, "type", "path", "prefix", "expire", "tag_prefix", "serialize"); err != nil {
			return storeSpec{}, err
		}
		rawPath, pathExists := storeConfig["path"]
		pathValue, pathValid := rawPath.(string)
		if !pathExists || !pathValid {
			return storeSpec{}, fmt.Errorf("文件缓存 store %q 的 path 必须是字符串", name)
		}
		if pathValue == "" {
			pathValue = "cache"
		}
		path, err := apppath.Storage(runtimePath, pathValue)
		if err != nil {
			return storeSpec{}, fmt.Errorf("文件缓存 store %q 路径非法: %w", name, err)
		}
		spec.path = path
		spec.confineToRuntime = !filepath.IsAbs(pathValue) && filepath.VolumeName(pathValue) == ""
	case "redis":
		if err := rejectUnknownFields(
			name,
			storeConfig,
			"type", "host", "port", "password", "select", "timeout_ms", "prefix", "expire", "tag_prefix", "serialize", "allow_flush_db", "key_layout",
			"tls_enable", "tls_server_name", "tls_insecure_skip_verify",
		); err != nil {
			return storeSpec{}, err
		}
		if err := validateRedisPrefix(name, storeConfig); err != nil {
			return storeSpec{}, err
		}
		spec.redisConfig = make(map[string]interface{}, len(storeConfig)-1)
		for key, value := range storeConfig {
			if key != "type" && key != "expire" && key != "tag_prefix" && key != "serialize" {
				spec.redisConfig[key] = value
			}
		}
	default:
		return storeSpec{}, fmt.Errorf("缓存 store %q 使用不支持的驱动 %q", name, driverType)
	}
	return spec, nil
}

func rejectUnknownFields(name string, config map[string]interface{}, allowed ...string) error {
	allowedSet := make(map[string]bool, len(allowed))
	for _, field := range allowed {
		allowedSet[field] = true
	}
	for field := range config {
		if !allowedSet[field] {
			return fmt.Errorf("缓存 store %q 包含未知配置项 %q", name, field)
		}
	}
	return nil
}

func validStoreName(name string) bool {
	return name == strings.TrimSpace(name) && storeNamePattern.MatchString(name)
}
