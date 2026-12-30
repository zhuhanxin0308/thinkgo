package cacheconfig

import (
	"fmt"
	"strings"

	redisDriver "github.com/zhuhanxin0308/thinkgo/v3/cache/driver/redis"
)

const maxRedisPrefixBytes = 256 // Redis 命名空间前缀的最大字节数。

// validateRedisPrefix 要求应用配置默认使用非空 namespace；全库清理只能显式授权。
func validateRedisPrefix(name string, storeConfig map[string]interface{}) error {
	rawPrefix, hasPrefix := storeConfig["prefix"]
	rawAllowFlush, hasAllowFlush := storeConfig["allow_flush_db"]
	allowFlush, allowFlushValid := rawAllowFlush.(bool)
	if hasAllowFlush && !allowFlushValid {
		return fmt.Errorf("redis 缓存 store %q 的 allow_flush_db 必须是布尔值", name)
	}
	if !hasPrefix {
		if !allowFlush {
			return fmt.Errorf("redis 缓存 store %q 必须配置非空 prefix；独占数据库才可显式设置 allow_flush_db=true", name)
		}
		return nil
	}
	prefix, valid := rawPrefix.(string)
	if !valid {
		return fmt.Errorf("redis 缓存 store %q 的 prefix 必须是非空字符串", name)
	}
	if err := validateRedisNamespacePrefix(prefix); err != nil {
		return fmt.Errorf("redis 缓存 store %q 的 prefix 非法: %w", name, err)
	}
	if strings.TrimSpace(prefix) == "" && !allowFlush {
		return fmt.Errorf("redis 缓存 store %q 的 prefix 必须是非空字符串", name)
	}
	return nil
}

// validateRedisNamespacePrefix 保留 Redis 前缀预算，并在启动时拒绝会令安全清理范围产生歧义的保留标记。
func validateRedisNamespacePrefix(prefix string) error {
	if len(prefix) > maxRedisPrefixBytes {
		return fmt.Errorf("%w: prefix 必须是不超过 %d 字节的字符串", redisDriver.ErrInvalidRedisConfig, maxRedisPrefixBytes)
	}
	for _, marker := range []string{"__thinkgo_lock__:", "__thinkgo_cache_fence__:"} {
		if strings.Contains(prefix, marker) {
			return fmt.Errorf("%w: prefix 不能包含保留标记 %q，请改用不含该标记的命名空间", redisDriver.ErrInvalidRedisConfig, marker)
		}
	}
	return nil
}
