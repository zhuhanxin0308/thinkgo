package cache

import (
	"strconv"
	"testing"
	"time"

	cacheDriver "github.com/zhuhanxin0308/thinkgo/v3/cache/driver"
)

// Measure a real Remember hit. The reference driver isolates the cost of the
// framework's defensive copy from any additional copying done by a backend.
func BenchmarkRememberByteHit(b *testing.B) {
	for _, size := range []int{4 << 10, 64 << 10, 1 << 20} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			memory := cacheDriver.NewMemory()
			source := make([]byte, size)
			manager := NewCache(nil, &rememberReferenceDriver{Driver: memory, value: source, found: true})
			miss := func() (interface{}, error) { b.Fatal("unexpected cache miss"); return nil, nil }
			b.ReportAllocs()
			b.SetBytes(int64(size))
			for b.Loop() {
				v, err := manager.Remember("shared", time.Minute, miss)
				if err != nil || len(v.([]byte)) != size {
					b.Fatalf("invalid Remember result: %T, %v", v, err)
				}
			}
		})
	}
}
