package cache

import (
	"errors"
	"strings"
	"testing"
	"time"

	cacheDriver "github.com/zhuhanxin0308/thinkgo/v3/cache/driver"
)

func TestIssue39ConfigureStoreRejectsIgnoredPrefixAtomically(t *testing.T) {
	backend := &thinkPHPStoreDriver{}
	manager := NewCache(nil, backend)
	t.Cleanup(func() {
		if err := manager.Close(); err != nil {
			t.Error(err)
		}
	})
	const alias = "primary"
	if err := manager.RegisterStore(alias, backend); err != nil {
		t.Fatal(err)
	}
	views := map[string]time.Duration{defaultStoreName: time.Minute, alias: time.Second}
	for name, ttl := range views {
		if err := manager.ConfigureStore(name, StoreOptions{Expire: ttl}); err != nil {
			t.Fatal(err)
		}
	}
	for name := range views {
		for _, options := range []StoreOptions{
			{Prefix: "租户:"}, {Prefix: " "}, {TagPrefix: "tag:"}, {TagPrefix: "标签:"}, {TagPrefix: " "},
			{Prefix: "租户:", TagPrefix: "标签:"},
		} {
			options.Expire = time.Hour
			err := manager.ConfigureStore(name, options)
			if !errors.Is(err, ErrInvalidCacheStore) || !strings.Contains(err.Error(), "NewNamespaceDriver") {
				t.Errorf("运行期设置前缀应返回命名空间指引：%s，%+v，%v", name, options, err)
			}
		}
	}
	for name, ttl := range views {
		view, err := manager.Store(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := view.Set("key", "value"); err != nil || backend.ttl != ttl {
			t.Errorf("被拒绝的设置改变了视图默认有效期：%s，实际 %s，期望 %s，错误 %v", name, backend.ttl, ttl, err)
		}
	}
}

func TestIssue39ExplicitNamespacesKeepSharedBackendIsolated(t *testing.T) {
	backend := cacheDriver.NewMemory()
	a, err := NewNamespaceDriver(backend, "tenant-a:", "tag:")
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewNamespaceDriver(backend, "tenant-b:", "tag:")
	if err != nil {
		t.Fatal(err)
	}
	manager := NewCache(nil, a)
	t.Cleanup(func() {
		if err := manager.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := manager.RegisterStore("b", b); err != nil {
		t.Fatal(err)
	}
	other, err := manager.Store("b")
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.ConfigureStore(defaultStoreName, StoreOptions{Expire: time.Minute}); err != nil {
		t.Fatal(err)
	}
	if err := manager.Set("same", "A"); err != nil {
		t.Fatal(err)
	}
	if err := other.Set("same", "B"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		store *Cache
		want  string
	}{{manager, "A"}, {other, "B"}} {
		value, found, err := tc.store.Get("same")
		if err != nil || !found || value != tc.want {
			t.Fatalf("read crossed namespaces: %v %v %v", value, found, err)
		}
	}
	if err := manager.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, found, err := manager.Get("same"); err != nil || found {
		t.Fatalf("local flush failed: %v %v", found, err)
	}
	if value, found, err := other.Get("same"); err != nil || !found || value != "B" {
		t.Fatalf("flush crossed namespaces: %v %v %v", value, found, err)
	}
}

// 有效期、业务前缀和标签前缀按字段顺序报告错误，已配置的有效期保持可观测的一致性。
func TestConfigureStoreRetainsNamespaceValidationErrors(t *testing.T) {
	backend := &thinkPHPStoreDriver{}
	manager := NewCache(nil, backend)
	const original = time.Minute
	if err := manager.ConfigureStore(defaultStoreName, StoreOptions{Expire: original}); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		options StoreOptions
		want    error
	}{
		{StoreOptions{Expire: -time.Second, Prefix: "a\n", TagPrefix: "b\n"}, ErrInvalidCacheTTL},
		{StoreOptions{Prefix: "a\n", TagPrefix: "b\n"}, ErrInvalidCacheKey},
		{StoreOptions{Prefix: string([]byte{0xff})}, ErrInvalidCacheKey},
		{StoreOptions{Prefix: strings.Repeat("a", maxCacheKeyBytes+1)}, ErrInvalidCacheKey},
		{StoreOptions{Prefix: "租户:", TagPrefix: "b\n"}, ErrInvalidCacheTag},
		{StoreOptions{TagPrefix: string([]byte{0xff})}, ErrInvalidCacheTag},
		{StoreOptions{TagPrefix: strings.Repeat("b", maxCacheTagBytes+1)}, ErrInvalidCacheTag},
	} {
		if err := manager.ConfigureStore(defaultStoreName, test.options); !errors.Is(err, test.want) {
			t.Errorf("配置拒绝原因错误：得到 %v，期望 %v", err, test.want)
		}
		if err := manager.Set("key", "value"); err != nil || backend.ttl != original {
			t.Errorf("拒绝非法字段后有效期错误：%s，错误 %v", backend.ttl, err)
		}
	}
}

func TestIssue39NamespaceValidationStillRejectsInvalidValues(t *testing.T) {
	backend := cacheDriver.NewMemory()
	for _, tc := range []struct {
		name, prefix, tag string
		want              error
	}{
		{"prefix_control", "tenant\x00:", "tag:", ErrInvalidCacheKey},
		{"prefix_utf8", string([]byte{0xff}), "tag:", ErrInvalidCacheKey},
		{"prefix_size", strings.Repeat("x", maxCacheKeyBytes+1), "tag:", ErrInvalidCacheKey},
		{"tag_control", "tenant:", "tag\n", ErrInvalidCacheTag},
		{"tag_utf8", "tenant:", string([]byte{0xff}), ErrInvalidCacheTag},
		{"tag_size", "tenant:", strings.Repeat("x", maxCacheTagBytes+1), ErrInvalidCacheTag},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewNamespaceDriver(backend, tc.prefix, tc.tag); !errors.Is(err, tc.want) {
				t.Fatalf("constructor validation: %v want %v", err, tc.want)
			}
		})
	}
	wrapper, err := NewNamespaceDriver(backend, "tenant:", "")
	if err != nil || wrapper.tagPrefix != "tag:" {
		t.Fatalf("default tag prefix: %v", err)
	}
	if _, err := NewNamespaceDriver(nil, "tenant:", "tag:"); !errors.Is(err, ErrCacheDriverNotConfigured) {
		t.Fatalf("nil driver accepted: %v", err)
	}
}
