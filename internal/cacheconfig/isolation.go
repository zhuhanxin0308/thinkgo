package cacheconfig

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/zhuhanxin0308/thinkgo/v3/cache"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/apppath"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/configjson"
)

const fileCacheResourcePrefix = "file:"

// validateDriverPathWithinRuntime 在驱动创建后再次校验真实目录，阻断校验和创建之间的符号链接竞态。
func validateDriverPathWithinRuntime(runtimePath string, driver cache.Driver) error {
	located, ok := driver.(interface{ CacheDirectory() string })
	if !ok {
		return errors.New("文件缓存驱动缺少目录信息")
	}
	cachePath := located.CacheDirectory()
	if cachePath == "" {
		return errors.New("文件缓存驱动路径为空")
	}
	if err := validatePathWithinRuntime(runtimePath, cachePath); err != nil {
		return fmt.Errorf("文件缓存真实目录越出应用 runtime: %w", err)
	}
	return nil
}

// validatePathWithinRuntime 在创建目录前解析已有路径组件，阻止相对配置通过符号链接逃出应用 runtime。
func validatePathWithinRuntime(runtimePath, cachePath string) error {
	runtimeReal, err := apppath.ResolveExisting(runtimePath)
	if err != nil {
		return fmt.Errorf("解析应用 runtime 失败: %w", err)
	}
	cacheReal, err := apppath.ResolveExisting(cachePath)
	if err != nil {
		return fmt.Errorf("解析缓存目录失败: %w", err)
	}
	if runtime.GOOS == "windows" {
		runtimeReal = strings.ToLower(runtimeReal)
		cacheReal = strings.ToLower(cacheReal)
	}
	relative, err := filepath.Rel(runtimeReal, cacheReal)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return fmt.Errorf("缓存目录必须位于应用 runtime 内: %q", cachePath)
	}
	return nil
}

// validateStoreIsolation 拒绝应用配置中会共享文件目录或 Redis namespace 的多个 store。
func validateStoreIsolation(specs []storeSpec) error {
	seen := make(map[string]string, len(specs))
	for _, spec := range specs {
		identity, valid := resourceIdentity(spec)
		if !valid {
			continue
		}
		if previous, exists := seen[identity]; exists {
			return fmt.Errorf("缓存 store %q 与 %q 共享同一后端 namespace，必须使用不同 path 或 prefix", previous, spec.name)
		}
		seen[identity] = spec.name
	}
	return nil
}

func resourceIdentity(spec storeSpec) (string, bool) {
	switch spec.driverType {
	case "file":
		path := filepath.Clean(spec.path)
		if runtime.GOOS == "windows" {
			path = strings.ToLower(path)
		}
		return fileCacheResourcePrefix + path, path != "."
	case "redis":
		return redisResourceIdentity(spec.redisConfig)
	default:
		return "", false
	}
}

func redisResourceIdentity(config map[string]interface{}) (string, bool) {
	host := "127.0.0.1"
	if raw, exists := config["host"]; exists {
		value, valid := raw.(string)
		if !valid {
			return "", false
		}
		host = strings.ToLower(value)
	}
	port := 6379
	if raw, exists := config["port"]; exists {
		value, err := configjson.NonNegativeInt(raw)
		if err != nil {
			return "", false
		}
		port = value
	}
	selectedDB := 0
	if raw, exists := config["select"]; exists {
		value, err := configjson.NonNegativeInt(raw)
		if err != nil {
			return "", false
		}
		selectedDB = value
	}
	prefix := ""
	if raw, exists := config["prefix"]; exists {
		value, valid := raw.(string)
		if !valid {
			return "", false
		}
		prefix = value
	}
	return fmt.Sprintf("redis:%s:%d:%d:%s", host, port, selectedDB, prefix), true
}
