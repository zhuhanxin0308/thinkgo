package config

import (
	"strconv"
	"testing"
)

func TestPathCachesKeepFIFOAcrossResets(t *testing.T) {
	cfg := NewConfig()
	names := cacheWorkload(maxConfigCacheEntries * 3)
	for index, name := range names {
		cfg.Get(name)
		// 热点命中和更新已有条目都不延后其原有的淘汰顺序。
		if index >= maxConfigCacheEntries {
			if _, ok := cfg.pathCache[names[index-maxConfigCacheEntries]]; ok {
				t.Fatal("分段缓存未淘汰最早条目")
			}
			if _, ok := cfg.lookupCache[names[index-maxConfigCacheEntries]]; ok {
				t.Fatal("查询缓存未淘汰最早条目")
			}
			oldest := names[index-maxConfigCacheEntries+1]
			cfg.Get(oldest)
			cfg.storeLookupCacheLocked(oldest, configLookupCacheEntry{value: index, found: true})
			if got := cfg.Get(oldest); got != index {
				t.Fatal("已有缓存条目的值未更新")
			}
		}
	}
	for _, reset := range []func(){func() { _ = cfg.Set("other", true) }, func() { cfg.ReplaceWithSnapshot(nil) }} {
		reset()
		if len(cfg.lookupCache) != 0 || len(cfg.pathCache) != maxConfigCacheEntries {
			t.Fatal("配置更新应仅清空查询缓存")
		}
		for _, name := range names[:maxConfigCacheEntries+1] {
			cfg.Get(name)
		}
		if _, exists := cfg.lookupCache[names[0]]; exists {
			t.Fatal("重置后最早查询条目未被淘汰")
		}
	}
}

func cacheWorkload(count int) []string {
	result := make([]string, count)
	for index := range result {
		result[index] = "service.value_" + strconv.Itoa(index)
	}
	return result
}

func BenchmarkConfigPathFIFO(b *testing.B) {
	names := cacheWorkload(maxConfigCacheEntries + 32)
	for _, mode := range []string{"命中", "顺序双缺失", "命中缺失混合", "仅队列维护"} {
		b.Run(mode, func(b *testing.B) {
			cfg := NewConfig()
			for _, name := range names[:maxConfigCacheEntries] {
				cfg.Get(name)
			}
			index := maxConfigCacheEntries
			hit := false
			b.ReportAllocs()
			for b.Loop() {
				name := names[index]
				if mode == "仅队列维护" {
					cfg.getPathPartsLocked(name)
					cfg.storeLookupCacheLocked(name, configLookupCacheEntry{})
				} else if mode == "命中" || mode == "命中缺失混合" && hit {
					cfg.Get(names[(index+len(names)-1)%len(names)])
				} else {
					cfg.Get(name)
				}
				hit = !hit
				if mode != "命中" && (mode != "命中缺失混合" || hit) {
					index = (index + 1) % len(names)
				}
			}
		})
	}
}
