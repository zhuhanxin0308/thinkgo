package framework

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/cache"
	cacheDriver "github.com/zhuhanxin0308/thinkgo/v3/cache/driver"
)

// TestCreateAppCacheRegistersDefaultAliasAndNamedStores 验证默认驱动同时可通过配置名称访问，且不同 store 相互隔离。
func TestCreateAppCacheRegistersDefaultAliasAndNamedStores(t *testing.T) {
	basePath := t.TempDir()
	app := &App{BasePath: basePath}
	manager, err := createAppCache(app, map[string]interface{}{
		"default": "file",
		"stores": map[string]interface{}{
			"file": map[string]interface{}{
				"type": "file",
				"path": "./runtime/cache",
			},
			"memory": map[string]interface{}{
				"type": "memory", "max_entries": 2,
			},
		},
	})
	if err != nil {
		t.Fatalf("创建多 store 缓存失败: %v", err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	fileStore, err := manager.Store("file")
	if err != nil {
		t.Fatalf("默认 file store 未按名称注册: %v", err)
	}
	memoryStore, err := manager.Store("memory")
	if err != nil {
		t.Fatalf("memory store 未注册: %v", err)
	}
	if err = manager.Set("shared", "file-value", 0); err != nil {
		t.Fatalf("写入默认缓存失败: %v", err)
	}
	if value, found, getErr := fileStore.Get("shared"); getErr != nil || !found || value != "file-value" {
		t.Fatalf("默认别名与 file store 未共享驱动: value=%#v found=%t err=%v", value, found, getErr)
	}
	if _, found, getErr := memoryStore.Get("shared"); getErr != nil || found {
		t.Fatalf("memory store 不应读到 file 数据: found=%t err=%v", found, getErr)
	}
	for _, entry := range []struct{ key, value string }{
		{key: "first", value: "1"},
		{key: "second", value: "2"},
		{key: "third", value: "3"},
	} {
		if err = memoryStore.Set(entry.key, entry.value, 0); err != nil {
			t.Fatalf("写入有界 memory store 失败: key=%s err=%v", entry.key, err)
		}
	}
	if _, found, getErr := memoryStore.Get("first"); getErr != nil || found {
		t.Fatalf("memory store 超过容量后应淘汰最早条目: found=%t err=%v", found, getErr)
	}
	if _, found, getErr := memoryStore.Get("third"); getErr != nil || !found {
		t.Fatalf("memory store 最新条目不应被淘汰: found=%t err=%v", found, getErr)
	}
	if _, statErr := os.Stat(filepath.Join(basePath, "runtime", "cache")); statErr != nil {
		t.Fatalf("相对文件缓存目录未归一化到应用根目录: %v", statErr)
	}
}

// TestCreateAppCacheRejectsInvalidConfiguration 验证缓存配置错误在创建任何隐式回退驱动前明确失败。
func TestCreateAppCacheRejectsInvalidConfiguration(t *testing.T) {
	basePath := t.TempDir()
	validFileStore := map[string]interface{}{
		"file": map[string]interface{}{"type": "file", "path": "./runtime/cache"},
	}
	testCases := map[string]map[string]interface{}{
		"未知顶层字段": {
			"default": "file", "stores": validFileStore, "unexpected": true,
		},
		"默认 store 不存在": {
			"default": "missing", "stores": validFileStore,
		},
		"expire 为负数": {
			"default": "file",
			"stores": map[string]interface{}{
				"file": map[string]interface{}{"type": "file", "path": "./runtime/cache", "expire": float64(-1)},
			},
		},
		"相对路径越界": {
			"default": "file",
			"stores": map[string]interface{}{
				"file": map[string]interface{}{"type": "file", "path": "../outside"},
			},
		},
		"路径控制字符": {
			"default": "file",
			"stores": map[string]interface{}{
				"file": map[string]interface{}{"type": "file", "path": "runtime/\tcache"},
			},
		},
		"memory 容量为负数": {
			"default": "memory",
			"stores": map[string]interface{}{
				"memory": map[string]interface{}{"type": "memory", "max_entries": -1},
			},
		},
		"memory 容量不是整数": {
			"default": "memory",
			"stores": map[string]interface{}{
				"memory": map[string]interface{}{"type": "memory", "max_entries": 1.5},
			},
		},
		"Redis 类型错误": {
			"default": "redis",
			"stores": map[string]interface{}{
				"redis": map[string]interface{}{"type": "redis", "timeout_ms": "slow"},
			},
		},
		"Redis 缺少安全命名空间": {
			"default": "redis",
			"stores": map[string]interface{}{
				"redis": map[string]interface{}{"type": "redis"},
			},
		},
		"重复文件缓存目录": {
			"default": "file",
			"stores": map[string]interface{}{
				"file":   map[string]interface{}{"type": "file", "path": "./runtime/cache"},
				"backup": map[string]interface{}{"type": "file", "path": "runtime/cache"},
			},
		},
		"重复 Redis 命名空间": {
			"default": "redis",
			"stores": map[string]interface{}{
				"redis":  map[string]interface{}{"type": "redis", "prefix": "thinkgo:"},
				"backup": map[string]interface{}{"type": "redis", "prefix": "thinkgo:"},
			},
		},
		"不支持的驱动": {
			"default": "unknown",
			"stores": map[string]interface{}{
				"unknown": map[string]interface{}{"type": "unknown"},
			},
		},
	}
	for name, cacheConfig := range testCases {
		t.Run(name, func(t *testing.T) {
			manager, err := createAppCache(&App{BasePath: basePath}, cacheConfig)
			if err == nil || manager != nil {
				t.Fatalf("非法配置应失败且不返回管理器: manager=%#v err=%v", manager, err)
			}
		})
	}
}

// TestCreateAppCacheRejectsRelativeSymlinkEscape 验证相对缓存路径不能通过 runtime 内符号链接逃出应用目录。
func TestCreateAppCacheRejectsRelativeSymlinkEscape(t *testing.T) {
	basePath := t.TempDir()
	runtimePath := filepath.Join(basePath, "runtime")
	outsidePath := filepath.Join(basePath, "outside")
	if err := os.MkdirAll(runtimePath, 0o700); err != nil {
		t.Fatalf("创建 runtime 测试目录失败: %v", err)
	}
	if err := os.MkdirAll(outsidePath, 0o700); err != nil {
		t.Fatalf("创建外部测试目录失败: %v", err)
	}
	linkPath := filepath.Join(runtimePath, "linked")
	if err := os.Symlink(outsidePath, linkPath); err != nil {
		t.Skipf("当前环境不允许创建符号链接: %v", err)
	}
	config := map[string]interface{}{
		"default": "file",
		"stores": map[string]interface{}{
			"file": map[string]interface{}{"type": "file", "path": "runtime/linked/cache"},
		},
	}
	manager, err := createAppCache(&App{BasePath: basePath}, config)
	if manager != nil || err == nil {
		t.Fatalf("符号链接逃逸路径应失败且不返回管理器: manager=%#v err=%v", manager, err)
	}
	if _, statErr := os.Stat(filepath.Join(outsidePath, "cache")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("拒绝路径后不应在 runtime 外创建缓存目录: %v", statErr)
	}
}

// TestCreateAppCacheRejectsRedisPrefixWithWrongTypeWhenFlushAuthorized 验证危险授权不会放宽命名空间类型校验。
func TestCreateAppCacheRejectsRedisPrefixWithWrongTypeWhenFlushAuthorized(t *testing.T) {
	basePath := t.TempDir()
	config := map[string]interface{}{
		"default": "redis",
		"stores": map[string]interface{}{
			"redis": map[string]interface{}{
				"type": "redis", "prefix": true, "allow_flush_db": true,
			},
		},
	}
	if manager, err := createAppCache(&App{BasePath: basePath}, config); manager != nil || err == nil {
		t.Fatalf("prefix 类型错误不应被 allow_flush_db 放宽: manager=%#v err=%v", manager, err)
	}
}

// TestInitializeDoesNotFallbackFromInvalidCacheConfig 验证应用启动不会把非法缓存配置静默替换成文件驱动。
func TestInitializeDoesNotFallbackFromInvalidCacheConfig(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	invalidCache := `{
  "default": "file",
  "stores": {
    "file": {"type": "file", "path": "./runtime/cache", "expire": -1}
  }
}`
	if err := os.WriteFile(filepath.Join(basePath, "config", "cache.json"), []byte(invalidCache), 0o600); err != nil {
		t.Fatalf("写入非法缓存配置失败: %v", err)
	}
	app, _ := initializeTestConsoleApp(t, basePath)
	if startupErr := app.StartupError(); startupErr == nil || !strings.Contains(startupErr.Error(), "初始化缓存失败") {
		t.Fatalf("非法缓存配置未进入启动错误: %v", startupErr)
	}
	if _, _, err := app.cache.Get("key"); !errors.Is(err, cache.ErrCacheDriverNotConfigured) {
		t.Fatalf("非法配置后不应安装隐式回退驱动，实际为 %v", err)
	}
}

func TestAppCacheRejectsOverflowingExpireBeforeCreatingFileStore(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("此秒数在 32 位平台已由整数解析拒绝")
	}
	app := NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })
	const directory = "overflow-cache"
	// 这个秒数在 int64 中合法，乘以 time.Second 后会回绕到微小的正有效期。
	expire := json.Number("18446744074")
	manager, err := createAppCache(app, map[string]interface{}{
		"default": "disk",
		"stores": map[string]interface{}{
			"disk": map[string]interface{}{"type": "file", "path": directory, "expire": expire},
		},
	})
	if manager != nil {
		_ = manager.Close()
	}
	if manager != nil || !errors.Is(err, cache.ErrInvalidCacheTTL) || !strings.Contains(err.Error(), "disk") ||
		!strings.Contains(err.Error(), "expire") {
		t.Errorf("溢出的有效期应在启动配置中返回明确错误: %v", err)
	}
	path := filepath.Join(app.ApplicationRuntimePath(), directory)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("非法有效期不应创建缓存目录: %v", err)
	}
}

func TestAppCacheAcceptsExactSupportedExpireBoundary(t *testing.T) {
	const limit = int64((100 * 365 * 24 * time.Hour) / time.Second)
	for _, seconds := range []int64{0, 3600, limit} {
		if strconv.IntSize < 64 && seconds > math.MaxInt32 {
			continue
		}
		spec, err := parseAppCacheStore(nil, "memory", map[string]interface{}{"type": "memory", "expire": seconds})
		if err != nil || spec.expire != time.Duration(seconds)*time.Second {
			t.Errorf("支持的有效期 %d 秒应保持原值: %v, %v", seconds, spec.expire, err)
		}
	}
	if strconv.IntSize >= 64 {
		if _, err := parseAppCacheStore(nil, "memory", map[string]interface{}{"type": "memory", "expire": limit + 1}); !errors.Is(err, cache.ErrInvalidCacheTTL) {
			t.Fatalf("超过有效期上限一秒也应拒绝: %v", err)
		}
	}
}

func memoryBudgetConfig() map[string]interface{} {
	return map[string]interface{}{"type": "memory", "max_entries": 16, "max_value_bytes": 512, "max_bytes": 8192, "max_locks": 8, "expire": 60}
}

func TestAppMemoryBudgetConfiguration(t *testing.T) {
	for _, value := range []interface{}{512, int64(512), json.Number("512"), float64(512)} {
		raw := memoryBudgetConfig()
		raw["max_value_bytes"] = value
		spec, err := parseAppCacheStore(func(path string) (string, error) { return path, nil }, "memory", raw)
		if err != nil || spec.memoryBudget == nil || spec.memoryBudget.MaxValueBytes != 512 {
			t.Fatal(spec, err)
		}
		backend, err := createAppCacheDriver(spec)
		if err != nil {
			t.Fatal(err)
		}
		if err := backend.Set("payload", strings.Repeat("x", 512), 0); !errors.Is(err, cacheDriver.ErrMemoryValueTooLarge) {
			t.Fatal("factory did not enforce budget", err)
		}
	}
	for _, mutation := range []func(map[string]interface{}){
		func(m map[string]interface{}) { delete(m, "max_entries") },
		func(m map[string]interface{}) { delete(m, "max_value_bytes") },
		func(m map[string]interface{}) { delete(m, "max_bytes") },
		func(m map[string]interface{}) { delete(m, "max_locks") },
		func(m map[string]interface{}) { m["max_entries"] = 0 },
		func(m map[string]interface{}) { m["max_value_bytes"] = 0 },
		func(m map[string]interface{}) { m["max_value_bytes"] = -1 },
		func(m map[string]interface{}) { m["max_value_bytes"] = 1.5 },
		func(m map[string]interface{}) { m["max_locks"] = true },
		func(m map[string]interface{}) { m["max_bytes"] = "8192" },
		func(m map[string]interface{}) { m["max_bytes"] = 511 },
	} {
		raw := memoryBudgetConfig()
		mutation(raw)
		if _, err := parseAppCacheStore(func(path string) (string, error) { return path, nil }, "memory", raw); !errors.Is(err, cacheDriver.ErrInvalidMemoryBudget) {
			t.Fatalf("accepted incomplete/invalid budget %v: %v", raw, err)
		}
	}
}

func TestAppMemoryBudgetCacheFacade(t *testing.T) {
	app := NewApp(t.TempDir())
	manager, err := createAppCache(app, map[string]interface{}{"default": "memory", "stores": map[string]interface{}{"memory": memoryBudgetConfig()}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	if err := manager.Set("value", "first"); err != nil {
		t.Fatal(err)
	}
	if err := manager.Set("value", strings.Repeat("x", 1024)); !errors.Is(err, cacheDriver.ErrMemoryValueTooLarge) {
		t.Fatal("facade accepted large payload", err)
	}
	// A failed facade Set may advance its fencing ticket and invalidate the old
	// value; either a miss or the old value is safe, never the rejected payload.
	got, found, err := manager.Get("value")
	if err != nil || found && got != "first" {
		t.Fatal(got, found, err)
	}
	if err := manager.Set("value", "replacement"); err != nil {
		t.Fatal(err)
	}
	got, found, err = manager.Get("value")
	if err != nil || !found || got != "replacement" {
		t.Fatal(got, found, err)
	}
	if err := manager.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, found, err := manager.Get("value"); err != nil || found {
		t.Fatal(found, err)
	}
}

func TestAppMemoryBudgetLocalTimestampFromCacheJSON(t *testing.T) {
	root := t.TempDir()
	writeBatch5BaseConfigs(t, root, `{"app_name":"budget-time","app_env":"test"}`)
	if err := os.WriteFile(filepath.Join(root, "config", "cache.json"), []byte(`{"default":"memory","stores":{"memory":{"type":"memory","max_entries":64,"max_value_bytes":16384,"max_bytes":1048576,"max_locks":8}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	app := NewAppUninitialized(root)
	t.Cleanup(func() { _ = app.Close() })
	if err := app.Initialize(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	type event struct {
		At  time.Time
		IDs []int
	}
	input := []event{{At: now, IDs: []int{7}}}
	if err := app.Cache().Set("stamp", input, time.Minute); err != nil {
		t.Fatal(err)
	}
	input[0].IDs[0] = 8
	got, found, err := app.Cache().Get("stamp")
	if err != nil || !found {
		t.Fatalf("timestamp not found: %v, %v", found, err)
	}
	entry := got.([]event)[0]
	if entry.At != now || entry.IDs[0] != 7 {
		t.Fatalf("timestamp or nested copy changed: %+v", entry)
	}
}

func TestAppCacheDefaultAliasSharesInvalidation(t *testing.T) {
	for _, kind := range []string{"memory", "file"} {
		for _, direction := range []string{"default-to-named", "named-to-default"} {
			for _, operation := range []string{"forget", "prefix", "flush", "tag"} {
				t.Run(kind+"/"+direction+"/"+operation, func(t *testing.T) {
					manager := newIssue148AppCache(t, &App{BasePath: t.TempDir()}, kind)
					named, err := manager.Store("primary")
					if err != nil {
						t.Fatal(err)
					}
					other, err := manager.Store("other")
					if err != nil {
						t.Fatal(err)
					}
					writer, invalidator := manager, named
					if direction == "named-to-default" {
						writer, invalidator = named, manager
					}
					tagged, err := writer.Tag("catalog")
					if err != nil {
						t.Fatal(err)
					}
					// 多次写入使另一别名的独立起始序列不能误打误撞覆盖本记录。
					for _, value := range []string{"first", "old"} {
						if err := tagged.Set("item:one", value, 0); err != nil {
							t.Fatal(err)
						}
					}
					if err := writer.Set("unrelated", "keep", 0); err != nil {
						t.Fatal(err)
					}
					otherTagged, err := other.Tag("catalog")
					if err != nil {
						t.Fatal(err)
					}
					if err := otherTagged.Set("item:one", "isolated", 0); err != nil {
						t.Fatal(err)
					}
					assertIssue148AppValue(t, invalidator, "item:one", "old", true)
					switch operation {
					case "forget":
						err = invalidator.Forget("item:one")
					case "prefix":
						err = invalidator.ClearPrefix("item:")
					case "flush":
						err = invalidator.Flush()
					case "tag":
						var view *cache.TaggedCache
						view, err = invalidator.Tag("catalog")
						if err == nil {
							err = view.Flush()
						}
					}
					if err != nil {
						t.Fatalf("跨别名失效失败: %v", err)
					}
					for _, view := range []*cache.Cache{manager, named} {
						assertIssue148AppValue(t, view, "item:one", nil, false)
						assertIssue148AppValue(t, view, "unrelated", "keep", operation != "flush")
					}
					assertIssue148AppValue(t, other, "item:one", "isolated", true)
					if err := invalidator.Set("item:one", "new", 0); err != nil {
						t.Fatalf("失效后从另一入口写入失败: %v", err)
					}
					assertIssue148AppValue(t, writer, "item:one", "new", true)
					if err := tagged.Flush(); err != nil {
						t.Fatal(err)
					}
					for _, view := range []*cache.Cache{manager, named} {
						assertIssue148AppValue(t, view, "item:one", "new", true)
					}
					// 旧标签的反向关系必须解除，其他 store 的同名标签则仍可独立清理。
					if err := otherTagged.Flush(); err != nil {
						t.Fatal(err)
					}
					assertIssue148AppValue(t, other, "item:one", nil, false)
					assertIssue148AppValue(t, writer, "item:one", "new", true)
				})
			}
		}
	}
}

func TestAppFileCacheAliasMetadataSurvivesFactoryRecreation(t *testing.T) {
	for _, direction := range []string{"default-to-named", "named-to-default"} {
		t.Run(direction, func(t *testing.T) {
			app := &App{BasePath: t.TempDir()}
			first := newIssue148AppCache(t, app, "file")
			writer := first
			var err error
			if direction == "named-to-default" {
				writer, err = first.Store("primary")
				if err != nil {
					t.Fatal(err)
				}
			}
			tagged, err := writer.Tag("persisted")
			if err != nil {
				t.Fatal(err)
			}
			if err := tagged.Set("persisted:key", "old", 0); err != nil {
				t.Fatal(err)
			}
			if err := first.Close(); err != nil {
				t.Fatal(err)
			}
			second := newIssue148AppCache(t, app, "file")
			invalidator := second
			if direction == "default-to-named" {
				invalidator, err = second.Store("primary")
				if err != nil {
					t.Fatal(err)
				}
			}
			assertIssue148AppValue(t, invalidator, "persisted:key", "old", true)
			reopenedTag, err := invalidator.Tag("persisted")
			if err != nil {
				t.Fatal(err)
			}
			if err := reopenedTag.Flush(); err != nil {
				t.Fatalf("重建工厂后跨别名清理标签失败: %v", err)
			}
			assertIssue148AppValue(t, second, "persisted:key", nil, false)
			if err := invalidator.Set("persisted:key", "fresh", 0); err != nil {
				t.Fatal(err)
			}
			assertIssue148AppValue(t, second, "persisted:key", "fresh", true)
		})
	}
}

func newIssue148AppCache(t *testing.T, app *App, kind string) *cache.Cache {
	t.Helper()
	stores := make(map[string]interface{})
	for _, name := range []string{"primary", "other"} {
		store := map[string]interface{}{"type": kind, "prefix": "租户:", "tag_prefix": "标签:"}
		if kind == "file" {
			store["path"] = "runtime/cache-" + name
		}
		stores[name] = store
	}
	manager, err := createAppCache(app, map[string]interface{}{
		"default": "primary",
		"stores":  stores,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := manager.Close(); err != nil {
			t.Errorf("关闭缓存工厂失败: %v", err)
		}
	})
	return manager
}

func assertIssue148AppValue(t *testing.T, view *cache.Cache, key string, want interface{}, wantFound bool) {
	t.Helper()
	value, found, err := view.Get(key)
	if err != nil || found != wantFound || found && value != want {
		t.Fatalf("缓存可见性错误: key=%q value=%v found=%t err=%v; want=%v found=%t", key, value, found, err, want, wantFound)
	}
}
