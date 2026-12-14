package redis

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/zhuhanxin0308/thinkgo/v3/cache"
)

func TestIsolatedRedisKeyLayout(t *testing.T) {
	s := miniredis.RunT(t)
	port, err := strconv.Atoi(s.Port())
	if err != nil {
		t.Fatal(err)
	}
	testIsolatedRedisKeyLayout(t, map[string]any{"host": s.Host(), "port": port}, "tests:")
}

func testIsolatedRedisKeyLayout(t *testing.T, config map[string]any, prefix string) {
	t.Helper()
	open := func(prefix, layout string) *Redis {
		conf := maps.Clone(config)
		conf["prefix"] = prefix
		conf["key_layout"] = layout
		backend, err := NewRedis(conf)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			// Each live run owns a fresh prefix; retire the test's protected
			// state too. A production Clear deliberately preserves this state.
			if backend.isolatedRoot != "" {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := deleteTestPrefix(ctx, backend, backend.isolatedRoot); err != nil {
					t.Error(err)
				}
			} else if err := backend.Clear(); err != nil {
				t.Error(err)
			}
			if err := backend.Close(); err != nil {
				t.Error(err)
			}
		})
		return backend
	}
	legacy := open(prefix, "legacy")
	isolated := open(prefix, "isolated-v1")
	neighbor := open(prefix+"sub:", "isolated-v1")
	if legacy.CacheResourceIdentity() == isolated.CacheResourceIdentity() {
		t.Fatal("distinct layouts coalesced")
	}
	// Narrow live reads/deletes to this run's unique isolated store. A shared
	// integration Redis may contain unrelated keys starting with "__".
	if err := isolated.Set("coexist", "keep", 0); err != nil {
		t.Fatal(err)
	}
	for _, rawPrefix := range []string{"__", "__thinkgo"} {
		conf := maps.Clone(config)
		conf["prefix"] = rawPrefix
		short, err := NewRedis(conf)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = short.Close() })
		scan := strings.TrimPrefix(isolated.isolatedRoot, rawPrefix)
		if err := short.ClearPrefix(scan); err != nil {
			t.Fatal(err)
		}
		if err := short.ClearPrefixIfContext(context.Background(), scan, nil, func(any) (bool, error) { return true, nil }); err != nil {
			t.Fatal(err)
		}
	}
	if got, found, err := isolated.Get("coexist"); err != nil || !found || got != "keep" {
		t.Fatal(got, found, err)
	}

	const key = "文档:[*]:__thinkgo_lock__:intro"
	parent, err := cache.NewNamespaceDriver(isolated, "父:", "")
	if err != nil {
		t.Fatal(err)
	}
	child, err := cache.NewNamespaceDriver(parent, "子:", "")
	if err != nil {
		t.Fatal(err)
	}
	outer, inner := cache.NewCache(nil, parent), cache.NewCache(nil, child)
	// Distinct generations must not be compared across scopes.
	if err := inner.Set(key, "child"); err != nil {
		t.Fatal(err)
	}
	if err := neighbor.Set(key, "neighbor", 0); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Set("legacy-value", "legacy", 0); err != nil {
		t.Fatal(err)
	}
	if owned, err := child.AcquireLock(managerLockKeyPrefix+"item", "current", time.Minute); err != nil || !owned {
		t.Fatal(owned, err)
	}
	if err := outer.Set(key, "parent"); err != nil {
		t.Fatal(err)
	}
	if err := outer.Set("keep", "keep"); err != nil {
		t.Fatal(err)
	}
	if err := outer.ClearPrefix("文档:[*]:"); err != nil {
		t.Fatal(err)
	}
	check := func(c *cache.Cache, key string, want any) {
		t.Helper()
		v, found, err := c.Get(key)
		if err != nil || found != (want != nil) || v != want {
			t.Fatalf("%q: got %v %v %v, want %v", key, v, found, err, want)
		}
	}
	check(outer, key, nil)
	check(outer, "keep", "keep")
	check(inner, key, "child")
	if err := outer.Set(key, "again"); err != nil {
		t.Fatal(err)
	}
	tag, err := outer.Tag("catalog")
	if err != nil {
		t.Fatal(err)
	}
	if err := tag.Set("catalog:__thinkgo_cache_fence__:entry", "tagged"); err != nil {
		t.Fatal(err)
	}
	if err := outer.Flush(); err != nil {
		t.Fatal(err)
	}
	check(outer, key, nil)
	check(outer, "keep", nil)
	check(outer, "catalog:__thinkgo_cache_fence__:entry", nil)
	check(inner, key, "child")
	if held, err := child.AcquireLock(managerLockKeyPrefix+"item", "new", time.Minute); err != nil || held {
		t.Fatal(held, err)
	}
	if held, err := child.RenewLock(managerLockKeyPrefix+"item", "current", time.Minute); err != nil || !held {
		t.Fatal(held, err)
	}
	if released, err := child.ReleaseLock(managerLockKeyPrefix+"item", "current"); err != nil || !released {
		t.Fatal(released, err)
	}
	if err := inner.Flush(); err != nil {
		t.Fatal(err)
	}
	check(inner, key, nil)
	if err := isolated.Set(key, "direct", 0); err != nil {
		t.Fatal(err)
	}
	if held, err := isolated.AcquireLock(key, "owner", time.Minute); err != nil || !held {
		t.Fatal(held, err)
	}
	if err := isolated.Clear(); err != nil {
		t.Fatal(err)
	}
	if found, err := isolated.Has(key); err != nil || found {
		t.Fatal(found, err)
	}
	if held, err := isolated.ReleaseLock(key, "owner"); err != nil || !held {
		t.Fatal(held, err)
	}
	const reservedLock = managerLockKeyPrefix + "direct"
	if held, err := isolated.AcquireLock(reservedLock, "real-owner", time.Minute); err != nil || !held {
		t.Fatal(held, err)
	}
	if err := isolated.Set(reservedLock, "data-not-an-owner", 0); err != nil {
		t.Fatal(err)
	}
	if held, err := isolated.ReleaseLock(reservedLock, "real-owner"); err != nil || !held {
		t.Fatal(held, err)
	}

	for driver, test := range map[*Redis][2]string{legacy: {"legacy-value", "legacy"}, neighbor: {key, "neighbor"}} {
		v, found, err := driver.Get(test[0])
		if err != nil || !found || v != test[1] {
			t.Fatalf("other store: %v %v %v", v, found, err)
		}
	}
}

// A short raw prefix overlaps the reserved physical root. Its legacy sweep
// must continue clearing normal entries without deleting an isolated store.
func TestShortLegacyPrefixCoexistsWithIsolatedRedis(t *testing.T) {
	server := miniredis.RunT(t)
	port, err := strconv.Atoi(server.Port())
	if err != nil {
		t.Fatal(err)
	}
	conf := map[string]any{"host": server.Host(), "port": port, "prefix": "new", "key_layout": "isolated-v1"}
	isolated, err := NewRedis(conf)
	if err != nil {
		t.Fatal(err)
	}
	defer isolated.Close()
	if err := isolated.Set("keep", "ok", 0); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"__", "__thinkgo"} {
		conf["prefix"] = prefix
		conf["key_layout"] = "legacy"
		raw, err := NewRedis(conf)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = raw.Close() })
		if err := raw.Set("ordinary", "remove", 0); err != nil {
			t.Fatal(err)
		}
		if err := raw.Clear(); err != nil {
			t.Fatalf("legacy Clear %q: %v", prefix, err)
		}
		if found, err := raw.Has("ordinary"); err != nil || found {
			t.Fatal(found, err)
		}
		if err := raw.Set("ordinary", "remove", 0); err != nil {
			t.Fatal(err)
		}
		manager := cache.NewCache(nil, raw)
		if err := manager.Flush(); err != nil {
			t.Fatalf("legacy Flush %q: %v", prefix, err)
		}
	}
	if v, found, err := isolated.Get("keep"); err != nil || !found || v != "ok" {
		t.Fatal(v, found, err)
	}
}

func TestIsolatedRedisLayoutConfigurationAndLegacyScope(t *testing.T) {
	for _, bad := range []any{false, 0, "", "future"} {
		if backend, err := NewRedis(map[string]any{"key_layout": bad}); backend != nil || !errors.Is(err, ErrInvalidRedisConfig) {
			t.Fatalf("accepted layout %v: %v", bad, err)
		}
	}
	physical := redisIsolatedRoot("商店") + "d:0::item"
	// No valid raw legacy prefix can consume the second sentinel past NUL.
	for n := 0; n <= strings.IndexByte(physical, 0); n++ {
		if eligible, err := redisClearKeyEligible(physical, physical[:n], physical[:n]); eligible || err != nil {
			t.Fatalf("legacy prefix %q can remove isolated data", physical[:n])
		}
	}
}

func TestIsolatedRedisLayoutMalformedNamesRemainAmbiguous(t *testing.T) {
	for _, suffix := range []string{"0:l:x", "Fx:l:x", "1a:l:x", "00:l:x", "61:q:x", "61:d:1:x:y", "61:d:00::x", "61:d:4:xx", "61:f:ordinary", "61:d:0:-", "61:d:-1::x"} {
		key := redisIsolatedMarker + suffix
		if allow, err := redisClearKeyEligible(key, "__", "__"); allow || !errors.Is(err, ErrAmbiguousRedisClearScope) {
			t.Fatalf("malformed layout %q: %v %v", suffix, allow, err)
		}
	}
}

const cleanupScanBatch = 256

// 只清理用例专属的物理前缀。先完成扫描并核对错误，再按批次删除。
func deleteTestPrefix(ctx context.Context, backend *Redis, prefix string) error {
	if prefix == "" {
		return ErrUnsafeRedisFlush
	}
	iter := backend.client.Scan(ctx, 0, redisScanPattern(prefix), cleanupScanBatch).Iterator()
	keys := slices.Collect(iter.Vals(ctx))
	if err := iter.Err(); err != nil {
		return err
	}
	for batch := range slices.Chunk(keys, cleanupScanBatch) {
		if err := backend.client.Del(ctx, batch...).Err(); err != nil {
			return err
		}
	}
	return nil
}

// 清理跨页键时不能因边扫描边删除而遗漏，也不能让通配符扩大测试前缀。
func TestCleanupRedisPrefixSpansPages(t *testing.T) {
	backend := newConditionalRedis(t)
	ctx := t.Context()
	const prefix = "fixture:*:"
	const neighbor = "fixture:other:1"
	if err := backend.client.Set(ctx, neighbor, "keep", 0).Err(); err != nil {
		t.Fatal(err)
	}
	for i := range cleanupScanBatch + 1 {
		if err := backend.client.Set(ctx, prefix+strconv.Itoa(i), "fixture", 0).Err(); err != nil {
			t.Fatal(err)
		}
	}
	if err := deleteTestPrefix(ctx, backend, ""); !errors.Is(err, ErrUnsafeRedisFlush) {
		t.Fatalf("空前缀应被拒绝: %v", err)
	}
	if err := deleteTestPrefix(ctx, backend, prefix); err != nil {
		t.Fatal(err)
	}
	if remaining, err := backend.client.Keys(ctx, "fixture:*").Result(); err != nil || len(remaining) != 1 || remaining[0] != neighbor {
		t.Fatalf("前缀清理范围错误: %v %v", remaining, err)
	}
}
