package redis

import (
	"encoding/hex"
	"strconv"
	"strings"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/cachekey"
)

const redisIsolatedMarker = cacheFenceMetadataPrefix + "\x00" + cacheFenceMetadataPrefix + "layout:v1:"

// Store boundaries are prefix-free (hex + a non-hex delimiter). Legacy global
// sweeps preserve the outer fence marker. A partial raw prefix cannot consume a
// second marker past NUL, which is not permitted in configured Redis prefixes.
func redisIsolatedRoot(prefix string) string {
	return redisIsolatedMarker + hex.EncodeToString([]byte(prefix)) + ":"
}

// An old raw store can have a short prefix such as "__". Its scanner must
// skip genuine v1 records, but malformed or unknown layouts remain ambiguous.
func isRedisIsolatedKey(key string) bool {
	raw, ok := strings.CutPrefix(key, redisIsolatedMarker)
	if !ok {
		return false
	}
	store, rest, ok := strings.Cut(raw, ":")
	if !ok || len(store) > 2*maxRedisPrefixBytes || len(store)%2 != 0 || strings.ToLower(store) != store {
		return false
	}
	prefix, err := hex.DecodeString(store)
	if err != nil || containsControlCharacter(string(prefix)) {
		return false
	}
	lane, tail, ok := strings.Cut(rest, ":")
	if !ok {
		return false
	}
	switch lane {
	case "e":
		digest, body, hasBody := strings.Cut(tail, ":")
		if !isCanonicalRedisHex(digest, 64) {
			return false
		}
		if !hasBody {
			return true
		}
		kind, rest, ok := strings.Cut(body, ":")
		if !ok || (kind != "data" && kind != "lock" && kind != "ticket") {
			return false
		}
		epoch, _, ok := strings.Cut(rest, ":")
		return ok && isCanonicalRedisHex(epoch, 32)
	case "l":
		return true // lock methods accept arbitrary caller-supplied names
	case "f":
		logical, valid := cachekey.LogicalKey(tail)
		return valid && strings.HasPrefix(logical, cacheFenceMetadataPrefix)
	case "d":
		length, framed, ok := strings.Cut(tail, ":")
		if !ok {
			return false
		}
		n, err := strconv.Atoi(length)
		if err != nil || strconv.Itoa(n) != length || n < 0 || n >= len(framed) || framed[n] != ':' {
			return false
		}
		logical, valid := cachekey.LogicalKey(framed[:n])
		return valid && logical == ""
	}
	return false
}

// Each framed namespace issues its own generations. Parent scans must never
// compare a child's generations to their own. Two distinct namespace chains
// get different data lanes; prefix searches operate on the business tail.
type redisDataScope struct {
	lane      string
	namespace string
	physical  string
}

func (c *Redis) dataScope(key string) redisDataScope {
	if c.isolatedRoot == "" {
		return redisDataScope{lane: c.prefix, physical: c.prefix + key}
	}
	logical, valid := cachekey.LogicalKey(key)
	if !valid {
		logical = key
	}
	return c.isolatedDataScope(key, logical)
}

func (c *Redis) isolatedDataScope(key, logical string) redisDataScope {
	namespace := key[:len(key)-len(logical)]
	lane := c.isolatedRoot + "d:" + strconv.Itoa(len(namespace)) + ":" + namespace + ":"
	return redisDataScope{lane: lane, namespace: namespace, physical: lane + logical}
}

func (s redisDataScope) logicalKey(physical string) string {
	return s.namespace + strings.TrimPrefix(physical, s.lane)
}

func (c *Redis) lockKey(key string) string {
	if c.isolatedRoot == "" {
		return c.prefix + key
	}
	return c.isolatedRoot + "l:" + key
}

func (c *Redis) withPrefix(key string) string {
	if c.isolatedRoot == "" {
		return c.prefix + key
	}
	logical, valid := cachekey.LogicalKey(key)
	if valid && strings.HasPrefix(logical, cacheFenceMetadataPrefix) {
		return c.isolatedRoot + "f:" + key
	}
	if !valid {
		logical = key
	}
	// Only lock operations can address the lock lane, even for reserved names.

	return c.isolatedDataScope(key, logical).physical
}

// In isolated mode SCAN addresses the data lane only, including tag indexes.
// Never guess whether a legacy key is business data by inspecting its value.
func (c *Redis) clearKeyEligible(key, scopePrefix string) (bool, error) {
	if c.isolatedRoot == "" {
		return redisClearKeyEligible(key, c.prefix, scopePrefix)
	}
	return strings.HasPrefix(key, scopePrefix), nil
}

func isCanonicalRedisHex(value string, n int) bool {
	if len(value) != n {
		return false
	}
	for _, ch := range value {
		if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f') {
			return false
		}
	}
	return true
}
