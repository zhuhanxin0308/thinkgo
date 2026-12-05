package cache

import (
	"errors"
	"fmt"
	"testing"
)

func TestKeyScopeAdmissionCountsOnlyDistinctNewKeys(t *testing.T) {
	raw := make(map[string]interface{}, maxCacheInvalidationScopes)
	for i := range maxCacheInvalidationScopes - 1 {
		raw[keyInvalidationScope(fmt.Sprintf("old:%d", i))] = "7"
	}
	keys := []string{"old:0", "new", "old:0", "new", "old:1"}
	value, remove, err := keyScopeWatermarks(raw, true, keys, 8)
	if err != nil || remove || len(value.(map[string]interface{})) != maxCacheInvalidationScopes {
		t.Fatalf("distinct boundary rejected: removed=%t err=%v", remove, err)
	}
	for _, key := range []string{"old:0", "old:1", "new"} {
		if v := value.(map[string]interface{})[keyInvalidationScope(key)]; v != "8" {
			t.Fatalf("scope %q: got %v", key, v)
		}
	}
	if v, remove, err := keyScopeWatermarks(raw, true, append(keys, "extra"), 8); !errors.Is(err, ErrCacheInvalidationCapacity) || remove || v != nil {
		t.Fatalf("excess distinct scope not rejected atomically: %v %t %v", v, remove, err)
	}
	if len(raw) != maxCacheInvalidationScopes-1 || raw[keyInvalidationScope("old:0")] != "7" {
		t.Fatal("failed admission changed prior watermark map")
	}
}

func BenchmarkOversizedKeyScopeAdmission(b *testing.B) {
	const n = 1024
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("key:%d", i)
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, _, err := keyScopeWatermarks(nil, false, keys, 42); !errors.Is(err, ErrCacheInvalidationCapacity) {
			b.Fatal(err)
		}
	}
}
