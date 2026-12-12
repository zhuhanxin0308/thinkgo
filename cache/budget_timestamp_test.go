package cache_test

import (
	"errors"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/cache"
	"github.com/zhuhanxin0308/thinkgo/v3/cache/driver"
)

func TestCacheBudgetedMemoryReturnsOriginalLocalTimestamp(t *testing.T) {
	backend, err := driver.NewMemoryWithBudgetInLocation(driver.MemoryBudget{MaxEntries: 64, MaxValueBytes: 16384, MaxBytes: 1 << 20, MaxLocks: 8}, time.Local)
	if err != nil {
		t.Fatal(err)
	}
	store := cache.NewCache(nil, backend)
	now := time.Now()
	type event struct {
		At  time.Time
		IDs []int
	}
	input := map[string][]event{"batch": {{At: now, IDs: []int{7}}}}
	if err = store.Set("event", input, time.Minute); err != nil {
		t.Fatal(err)
	}
	input["batch"][0].IDs[0] = 8
	for range 2 {
		got, ok, err := store.Get("event")
		if err != nil || !ok {
			t.Fatalf("get: %v, %v", ok, err)
		}
		record := got.(map[string][]event)["batch"][0]
		if record.At != now || record.IDs[0] != 7 {
			t.Fatalf("timestamp or snapshot changed: %+v", record)
		}
		record.IDs[0] = 9
	}
	foreign := time.FixedZone("not-configured", 3600)
	if err := store.Set("foreign", now.In(foreign), time.Minute); !errors.Is(err, driver.ErrUnsupportedMemoryValue) {
		t.Fatalf("accepted foreign location: %v", err)
	}
}
