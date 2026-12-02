package debug

import (
	"runtime"
	"testing"
	"time"
)

// 只测有效窗口内的并发读取，初始化和运行时采样均不计入缓存命中成本。
func BenchmarkMemStatsSamplerCachedAlloc(b *testing.B) {
	const reportedAlloc uint64 = 64 << 20
	sampler := newMemStatsSampler(time.Hour, func(stats *runtime.MemStats) {
		stats.Alloc = reportedAlloc
	})
	sampler.CurrentAlloc()
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if got := sampler.CurrentAlloc(); got != reportedAlloc {
				b.Errorf("缓存样本错误：%d", got)
				return
			}
		}
	})
}
