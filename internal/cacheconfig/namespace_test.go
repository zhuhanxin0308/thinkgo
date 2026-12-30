package cacheconfig

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/zhuhanxin0308/thinkgo/v3/cache"
	cacheDriver "github.com/zhuhanxin0308/thinkgo/v3/cache/driver"
	redisDriver "github.com/zhuhanxin0308/thinkgo/v3/cache/driver/redis"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/cachekey"
)

func TestAppCachePhysicalDirectoryIsIndependentOfNamespace(t *testing.T) {
	basePath := t.TempDir()
	runtimePath := filepath.Join(basePath, "runtime")
	cachePath := filepath.Join(runtimePath, "cache")
	backend, err := cacheDriver.NewFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	expectedPath, err := filepath.EvalSymlinks(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	identities := make(map[string]bool)
	for _, prefix := range []string{"", "tenant:|", "tenant:|nested:"} {
		wrapped, err := cache.NewNamespaceDriver(backend, prefix, "")
		if err != nil {
			t.Fatal(err)
		}
		if path := wrapped.CacheDirectory(); path != expectedPath {
			t.Fatalf("namespace %q changed the physical directory: %q", prefix, path)
		}
		identity := wrapped.CacheResourceIdentity()
		if identity == "" || identities[identity] {
			t.Fatalf("namespace %q did not retain an independent identity: %q", prefix, identity)
		}
		identities[identity] = true
		if err := validateDriverPathWithinRuntime(runtimePath, wrapped); err != nil {
			t.Fatalf("valid physical directory rejected for namespace %q: %v", prefix, err)
		}
		if err := validateDriverPathWithinRuntime(filepath.Join(basePath, "other-runtime"), wrapped); err == nil {
			t.Fatalf("namespace %q bypassed physical directory confinement", prefix)
		}
	}

	var missingFile *cacheDriver.File
	var missingNamespace *cache.NamespaceDriver
	if missingFile.CacheDirectory() != "" || missingNamespace.CacheDirectory() != "" {
		t.Fatal("missing drivers must not report a directory")
	}
	memory := cacheDriver.NewMemory()
	wrapped, err := cache.NewNamespaceDriver(memory, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if wrapped.CacheDirectory() != "" {
		t.Fatal("memory cache must not report a directory")
	}
	for _, driver := range []cache.Driver{memory, wrapped} {
		if err := validateDriverPathWithinRuntime(runtimePath, driver); err == nil {
			t.Fatal("file directory validation accepted a driver without a directory")
		}
	}
}

func TestCreateAppCacheFileNamespaceStartup(t *testing.T) {
	basePath := t.TempDir()
	prefixes := []string{"", "tenant:|", "tenant:|nested:"}
	managers := make([]*cache.Cache, 0, len(prefixes))
	for _, prefix := range prefixes {
		manager, err := newTestCache(basePath, map[string]interface{}{
			"default": "file",
			"stores": map[string]interface{}{
				"file": map[string]interface{}{"type": "file", "path": "runtime/cache", "prefix": prefix},
			},
		})
		if err != nil {
			t.Fatalf("file cache startup failed for namespace %q: %v", prefix, err)
		}
		t.Cleanup(func() { _ = manager.Close() })
		managers = append(managers, manager)
		if err := manager.Set("shared-key", prefix, 0); err != nil {
			t.Fatal(err)
		}
	}
	for index, manager := range managers {
		value, found, err := manager.Get("shared-key")
		if err != nil || !found || value != prefixes[index] {
			t.Fatalf("file namespace %q lost isolation: value=%v found=%t err=%v", prefixes[index], value, found, err)
		}
	}
	if err := managers[0].Flush(); err != nil {
		t.Fatal(err)
	}
	for index, manager := range managers[1:] {
		value, found, err := manager.Get("shared-key")
		if err != nil || !found || value != prefixes[index+1] {
			t.Fatalf("empty namespace flush affected another namespace: value=%v found=%t err=%v", value, found, err)
		}
	}
	entries, err := os.ReadDir(filepath.Join(basePath, "runtime"))
	if err != nil || len(entries) != 1 || entries[0].Name() != "cache" || !entries[0].IsDir() {
		t.Fatalf("file namespace created an unexpected physical directory: entries=%v err=%v", entries, err)
	}
}

func TestAppMemoryTagFlushSurvivesCapacityPressure(t *testing.T) {
	for _, test := range []struct {
		name      string
		prefix    string
		tagPrefix string
	}{
		{name: "defaults"},
		{name: "configured-unicode-prefixes", prefix: "租户:", tagPrefix: "标签:"},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := map[string]interface{}{"type": "memory", "max_entries": 6}
			if test.prefix != "" {
				store["prefix"] = test.prefix
				store["tag_prefix"] = test.tagPrefix
			}
			manager, err := newTestCache(t.TempDir(), map[string]interface{}{
				"default": "memory",
				"stores":  map[string]interface{}{"memory": store},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := manager.Close(); err != nil {
					t.Errorf("close configured cache: %v", err)
				}
			})
			tagged, err := manager.Tag("catalog")
			if err != nil {
				t.Fatal(err)
			}
			if err := tagged.Set("old", "old-value", 0); err != nil {
				t.Fatal(err)
			}
			if err := manager.Set("victim", "ordinary-value", 0); err != nil {
				t.Fatal(err)
			}
			if err := tagged.Set("live", "live-value", 0); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"pressure-one", "pressure-two"} {
				if err := manager.Set(key, key, 0); err != nil {
					t.Fatal(err)
				}
			}
			if value, found, err := manager.Get("live"); err != nil || !found || value != "live-value" {
				t.Fatalf("configured cache lost the live tagged member: value=%v found=%t err=%v", value, found, err)
			}
			if err := tagged.Flush(); err != nil {
				t.Fatalf("configured cache tag Flush failed: %v", err)
			}
			if value, found, err := manager.Get("live"); err != nil || found {
				t.Fatalf("configured cache tag Flush left its live member: value=%v found=%t err=%v", value, found, err)
			}
			for _, key := range []string{"pressure-one", "pressure-two"} {
				if value, found, err := manager.Get(key); err != nil || !found || value != key {
					t.Fatalf("configured tag Flush changed unrelated data: key=%q value=%v found=%t err=%v", key, value, found, err)
				}
			}
		})
	}
}

// 通过应用工厂写入具名视图，并从 Redis 核对正反索引都落到配置的标签键空间。
func TestAppCacheTagPrefixOwnsBothTagIndexes(t *testing.T) {
	server := miniredis.RunT(t)
	port, err := strconv.Atoi(server.Port())
	if err != nil {
		t.Fatal(err)
	}
	const prefix, tagPrefix = "租户:", "标签:"
	manager, err := newTestCache(t.TempDir(), map[string]any{
		"default": "primary",
		"stores": map[string]any{
			"primary": map[string]any{"type": "redis", "host": server.Host(), "port": port, "prefix": prefix, "tag_prefix": tagPrefix},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	alias, err := manager.Store("primary")
	if err != nil {
		t.Fatal(err)
	}
	tagged, err := alias.Tag("catalog")
	if err != nil {
		t.Fatal(err)
	}
	if err := tagged.Set("item", "stored"); err != nil {
		t.Fatal(err)
	}
	keys := server.Keys()
	for _, marker := range []string{cachekey.TagMetadataPrefix, cachekey.TagReverseMetadataPrefix} {
		physicalPrefix := cachekey.Namespace(prefix) + marker
		hasIndex := func(tag string) bool {
			return slices.ContainsFunc(keys, func(key string) bool {
				return strings.HasPrefix(key, physicalPrefix+cachekey.TagNamespace(tag))
			})
		}
		if !hasIndex(tagPrefix) || hasIndex("tag:") {
			t.Fatalf("标签索引未使用应用配置：%s，Redis 键 %v", marker, keys)
		}
	}
	defaultTag, err := manager.Tag("catalog")
	if err != nil {
		t.Fatal(err)
	}
	if err := defaultTag.Flush(); err != nil {
		t.Fatal(err)
	}
	if found, err := alias.Has("item"); err != nil || found {
		t.Fatalf("默认视图未清理具名视图的标签成员：%t，%v", found, err)
	}
}

func TestAppRedisNamespacePrefixCannotEscapeFraming(t *testing.T) {
	server := miniredis.RunT(t)
	host, portText, err := net.SplitHostPort(server.Addr())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	const emptyNamespace = "__thinkgo_namespace__:v2:0::"
	const firstPrefix = "tenant:"
	const secondPrefix = firstPrefix + emptyNamespace + "vip:"
	const collisionKey = "vip:" + emptyNamespace + "client"
	storeConfig := func(prefix string) map[string]interface{} {
		return map[string]interface{}{"type": "redis", "host": host, "port": port, "prefix": prefix}
	}
	configuration := map[string]interface{}{
		"default": "first",
		"stores": map[string]interface{}{
			"first":  storeConfig(firstPrefix),
			"second": storeConfig(secondPrefix),
		},
	}
	manager, err := newTestCache(t.TempDir(), configuration)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	second, err := manager.Store("second")
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Set("client", "protected", 0); err != nil {
		t.Fatal(err)
	}
	if value, found, err := manager.Get(collisionKey); err != nil || found {
		t.Fatalf("first Redis namespace disclosed second's entry: value=%v found=%t err=%v", value, found, err)
	}
	assertProtected := func(t *testing.T) {
		t.Helper()
		if value, found, err := second.Get("client"); err != nil || !found || value != "protected" {
			t.Fatalf("first Redis namespace changed second's entry: value=%v found=%t err=%v", value, found, err)
		}
	}
	for name, mutate := range map[string]func() error{
		"overwrite": func() error { return manager.Set(collisionKey, "local", 0) },
		"delete":    func() error { return manager.Forget(collisionKey) },
		"prefix":    func() error { return manager.ClearPrefix("vip:") },
		"flush":     manager.Flush,
	} {
		t.Run(name, func(t *testing.T) {
			if err := manager.Set(collisionKey, "local", 0); err != nil {
				t.Fatal(err)
			}
			assertProtected(t)
			if err := mutate(); err != nil {
				t.Fatal(err)
			}
			assertProtected(t)
			if name != "overwrite" {
				if _, found, err := manager.Get(collisionKey); err != nil || found {
					t.Fatalf("%s did not remove its own entry: found=%t err=%v", name, found, err)
				}
			}
		})
	}

	// Configuration and runtime identities must still reject the same namespace,
	// even though all application Redis clients now use an empty raw prefix.
	duplicate := map[string]interface{}{
		"default": "first",
		"stores": map[string]interface{}{
			"first":  storeConfig(firstPrefix),
			"second": storeConfig(firstPrefix),
		},
	}
	if duplicateManager, err := newTestCache(t.TempDir(), duplicate); err == nil || duplicateManager != nil {
		t.Fatalf("duplicate configured Redis namespace accepted: manager=%v err=%v", duplicateManager, err)
	}
	spec, err := parseStore("", "copy", storeConfig(firstPrefix))
	if err != nil {
		t.Fatal(err)
	}
	copyDriver, err := createDriver(spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeDriver(copyDriver) })
	if err := manager.RegisterStore("copy", copyDriver); !errors.Is(err, cache.ErrCacheStoreExists) {
		t.Fatalf("duplicate runtime Redis namespace accepted: %v", err)
	}
	if prefix := spec.redisConfig["prefix"]; prefix != firstPrefix {
		t.Fatalf("driver construction mutated configured Redis identity: %v", prefix)
	}
}

func TestAppRedisNamespaceValidatesPrefixBeforeConstruction(t *testing.T) {
	for _, test := range []struct {
		prefix string
		valid  bool
	}{
		{prefix: strings.Repeat("x", 256), valid: true},
		{prefix: strings.Repeat("x", 257)},
		{prefix: strings.Repeat("é", 128), valid: true},
		{prefix: strings.Repeat("é", 129)},
		{prefix: "tenant:__thinkgo_namespace__:v2:0::vip:", valid: true},
		{prefix: "tenant:__thinkgo_lock__:"},
		{prefix: "tenant:__thinkgo_cache_fence__:"},
	} {
		spec, err := parseStore("", "redis", map[string]interface{}{
			"type": "redis", "prefix": test.prefix,
		})
		if test.valid {
			if err != nil {
				t.Fatalf("valid %d-byte prefix rejected during parsing: %v", len(test.prefix), err)
			}
		} else {
			if !errors.Is(err, redisDriver.ErrInvalidRedisConfig) {
				t.Fatalf("invalid prefix accepted during parsing: %v", err)
			}
			// Direct internal construction must enforce the same restriction.
			spec = storeSpec{
				driverType:  "redis",
				prefix:      test.prefix,
				redisConfig: map[string]interface{}{"prefix": test.prefix},
			}
		}
		driver, err := createDriver(spec)
		if test.valid {
			if err != nil {
				t.Fatalf("valid %d-byte prefix rejected: %v", len(test.prefix), err)
			}
			if err := closeDriver(driver); err != nil {
				t.Fatal(err)
			}
		} else if driver != nil || !errors.Is(err, redisDriver.ErrInvalidRedisConfig) {
			t.Fatalf("invalid prefix accepted during construction: driver=%v err=%v", driver, err)
		}
	}
}

func TestAppCacheRedisIsolatedLayout(t *testing.T) {
	server := miniredis.RunT(t)
	port, err := strconv.Atoi(server.Port())
	if err != nil {
		t.Fatal(err)
	}
	manager, err := newTestCache(t.TempDir(), map[string]any{
		"default": "primary",
		"stores":  map[string]any{"primary": map[string]any{"type": "redis", "host": server.Host(), "port": port, "prefix": "购物车", "key_layout": "isolated-v1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	const key = "doc:__thinkgo_lock__:intro"
	if err := manager.Set(key, "stored"); err != nil {
		t.Fatal(err)
	}
	if err := manager.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, found, err := manager.Get(key); err != nil || found {
		t.Fatalf("found=%v err=%v", found, err)
	}
}

func TestAppCacheRedisEpochLayout(t *testing.T) {
	server := miniredis.RunT(t)
	port, err := strconv.Atoi(server.Port())
	if err != nil {
		t.Fatal(err)
	}
	manager, err := newTestCache(t.TempDir(), map[string]any{
		"default": "shop",
		"stores":  map[string]any{"shop": map[string]any{"type": "redis", "host": server.Host(), "port": port, "prefix": "cart", "key_layout": "isolated-v2"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	tag, err := manager.Tag("items")
	if err != nil {
		t.Fatal(err)
	}
	if err := tag.Set("sku", "present"); err != nil {
		t.Fatal(err)
	}
	if value, found, err := manager.Get("sku"); err != nil || !found || value != "present" {
		t.Fatal(value, found, err)
	}
	if err := tag.Flush(); err != nil {
		t.Fatal(err)
	}
	if value, found, err := manager.Get("sku"); err != nil || found {
		t.Fatal(value, found, err)
	}
}

// 构造后续存储失败时，已经建好的 Redis 存储也必须关闭。
func TestCacheRollbackClosesCreatedStores(t *testing.T) {
	server := miniredis.RunT(t)
	port, err := strconv.Atoi(server.Port())
	if err != nil {
		t.Fatal(err)
	}
	stores := make(map[string]cache.Driver)
	t.Cleanup(func() { _ = closeDrivers(stores) })
	for _, name := range []string{"first", "second"} {
		spec, err := parseStore("", name, map[string]any{
			"type": "redis", "host": server.Host(), "port": port, "prefix": name,
		})
		if err != nil {
			t.Fatal(err)
		}
		store, err := createDriver(spec)
		if err != nil {
			t.Fatal(err)
		}
		stores[name] = store
		if err := store.Set("key", "before", 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := closeDrivers(stores); err != nil {
		t.Fatal(err)
	}
	for name, store := range stores {
		if err := store.Set("key", "after", 0); err == nil {
			t.Errorf("回收后缓存 %q 仍能写入", name)
		}
	}
}

// 两个独立驱动在注册时才发现资源身份冲突，失败项和排在它后面的驱动都需要释放。
func TestCacheRegistrationFailureClosesEveryDriver(t *testing.T) {
	server := miniredis.RunT(t)
	port, err := strconv.Atoi(server.Port())
	if err != nil {
		t.Fatal(err)
	}
	drivers := make(map[string]cache.Driver)
	t.Cleanup(func() { _ = closeDrivers(drivers) })
	var specs []storeSpec
	for _, name := range []string{"primary", "conflict", "remaining"} {
		prefix := "shared"
		if name == "remaining" {
			prefix = "separate"
		}
		spec, err := parseStore("", name, map[string]any{
			"type": "redis", "host": server.Host(), "port": port, "prefix": prefix,
		})
		if err != nil {
			t.Fatal(err)
		}
		driver, err := createDriver(spec)
		if err != nil {
			t.Fatal(err)
		}
		drivers[name] = driver
		specs = append(specs, spec)
		if err := driver.Set("key", "before", 0); err != nil {
			t.Fatal(err)
		}
	}
	manager, err := registerStores("primary", specs, drivers)
	if manager != nil || !errors.Is(err, cache.ErrCacheStoreExists) {
		t.Fatalf("期望在注册时报告后端冲突，实际错误 %v", err)
	}
	for name, driver := range drivers {
		if err := driver.Set("key", "after", 0); err == nil {
			t.Errorf("注册失败后驱动 %q 仍能写入", name)
		}
	}
}
