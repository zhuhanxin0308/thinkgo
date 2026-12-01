package metrics

import (
	"net/http"
	"sync"
	"testing"
	"time"
)

// 每次请求都耗时一秒且返回 500；停止并发活动后，所有计数应对应完全相同的一组请求。
func TestResetKeepsCompletedObservationsTogether(t *testing.T) {
	registry := NewRegistry()
	registry.Enable()
	const rounds, samples = 50, 80
	for range rounds {
		registry.Reset()
		start := make(chan struct{})
		var workers sync.WaitGroup
		for _, observe := range []func(){
			func() { registry.Observe(http.StatusInternalServerError, time.Second) },
			func() { registry.End(registry.Begin(), http.StatusInternalServerError, time.Second) },
			func() { registry.EndHijacked(registry.Begin(), http.StatusInternalServerError, time.Second) },
			registry.Reset,
		} {
			workers.Go(func() {
				<-start
				for range samples {
					observe()
				}
			})
		}
		close(start)
		workers.Wait()
		result := registry.Snapshot()
		if result.InFlight != 0 || result.Errors != result.Requests || result.StatusClasses[4] != result.Requests ||
			result.DurationCount != result.Requests || result.DurationSum != float64(result.Requests) || result.HijackedKnown > result.Requests {
			t.Fatalf("所有写入结束后，一次观测仍被重置拆开：%#v", result)
		}
	}
}

func BenchmarkObserveCompletedRequest(b *testing.B) {
	registry := NewRegistry()
	registry.Enable()
	b.ReportAllocs()
	b.RunParallel(func(worker *testing.PB) {
		for worker.Next() {
			registry.Observe(http.StatusOK, time.Millisecond)
		}
	})
}
