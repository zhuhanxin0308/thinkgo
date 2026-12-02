package debug

import (
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

// 已发布的有效样本可供并发请求直接读取，包括内存用量恰为零的样本。
func TestMemStatsSamplerFreshReadsAvoidRefreshLock(t *testing.T) {
	const waitLimit = 2 * time.Second
	var calls atomic.Int32
	sampler := newMemStatsSampler(time.Second, func(*runtime.MemStats) { calls.Add(1) })
	at := time.Now()
	sampler.now = func() time.Time { return at }
	sampler.CurrentAlloc()

	result := make(chan uint64, 1)
	sampler.lock.Lock()
	go func() { result <- sampler.CurrentAlloc() }()
	select {
	case got := <-result:
		if got != 0 || calls.Load() != 1 {
			t.Errorf("读取有效样本时意外刷新：值 %d，采样次数 %d", got, calls.Load())
		}
		sampler.lock.Unlock()
	case <-time.After(waitLimit):
		sampler.lock.Unlock()
		<-result
		t.Fatal("有效窗口的请求仍在等待刷新锁")
	}
}

// 到期的并发请求共同等待新样本，不能在刷新完成前取得旧值。
func TestMemStatsSamplerWaitsForFreshPublication(t *testing.T) {
	const interval = time.Second
	const readers = 8
	var calls atomic.Uint64
	refreshStarted := make(chan struct{})
	release := make(chan struct{})
	sampler := newMemStatsSampler(interval, func(stats *runtime.MemStats) {
		number := calls.Add(1)
		if number == 2 {
			close(refreshStarted)
			<-release
		}
		stats.Alloc = number
	})
	at := time.Now()
	sampler.now = func() time.Time { return at }
	if first := sampler.CurrentAlloc(); first != 1 {
		t.Fatalf("初次采样序号错误：%d", first)
	}
	at = at.Add(interval)
	results := make(chan uint64, readers)
	go func() { results <- sampler.CurrentAlloc() }()
	select {
	case <-refreshStarted:
	case got := <-results:
		t.Fatalf("到期仍返回旧样本：%d", got)
	}
	started := make(chan struct{})
	for i := 1; i < readers; i++ {
		go func() {
			started <- struct{}{}
			results <- sampler.CurrentAlloc()
		}()
	}
	for i := 1; i < readers; i++ {
		<-started
	}
	close(release)
	for range readers {
		if got := <-results; got != 2 {
			t.Errorf("并发请求未取得同一新样本：%d", got)
		}
	}
	if calls.Load() != 2 {
		t.Errorf("同一窗口重复采样，累计次数：%d", calls.Load())
	}
}

// 窗口从采样开始计时。一次读取耗尽整个窗口时，下个请求应立即重新采样。
func TestMemStatsSamplerSlowReadExpiresAtStartOfWindow(t *testing.T) {
	const interval = time.Second
	at := time.Now()
	var calls uint64
	sampler := newMemStatsSampler(interval, func(stats *runtime.MemStats) {
		at = at.Add(interval)
		calls++
		stats.Alloc = calls
	})
	sampler.now = func() time.Time { return at }
	if first, second := sampler.CurrentAlloc(), sampler.CurrentAlloc(); first != 1 || second != 2 {
		t.Fatalf("采样耗时跨过窗口，连续两次应分别刷新：%d、%d", first, second)
	}
}

// 在读取时间后被挂起的请求，不能用旧时刻判断随后才发布的慢样本。
func TestMemStatsSamplerDoesNotReviveExpiredPublication(t *testing.T) {
	const interval = time.Second
	var calls, tick atomic.Uint64
	var pause atomic.Bool
	paused, resume := make(chan struct{}), make(chan struct{})
	start := time.Now()
	sampler := newMemStatsSampler(interval, func(stats *runtime.MemStats) {
		stats.Alloc = calls.Add(1)
		if stats.Alloc == 2 {
			tick.Add(1)
		}
	})
	sampler.now = func() time.Time {
		at := start.Add(time.Duration(tick.Load()) * interval)
		if pause.CompareAndSwap(true, false) {
			close(paused)
			<-resume
		}
		return at
	}
	sampler.CurrentAlloc()
	tick.Store(1)
	pause.Store(true)
	result := make(chan uint64, 1)
	go func() { result <- sampler.CurrentAlloc() }()
	<-paused
	tick.Store(2)
	if got := sampler.CurrentAlloc(); got != 2 {
		t.Errorf("竞争请求未刷新样本：%d", got)
	}
	close(resume)
	if got := <-result; got != 3 {
		t.Fatalf("竞争请求发布时样本已过期，等待读者仍取到样本 %d", got)
	}
}
