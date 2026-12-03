package driver

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestStrictMemoryCanonicalUTCTime(t *testing.T) {
	now := time.Date(2026, 12, 3, 8, 12, 30, 77, time.UTC)
	type event struct{ At time.Time }
	budget := MemoryBudget{MaxEntries: 4, MaxLocks: 1, MaxValueBytes: 4096, MaxBytes: 8192}
	m, err := NewMemoryWithBudget(budget)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []any{time.Time{}, now, event{At: now}, []time.Time{now}, map[string]any{"event": now}} {
		if err := m.Set("event", v, 0); err != nil {
			t.Fatalf("admit %T: %v", v, err)
		}
		got, found, err := m.Get("event")
		if err != nil || !found || !reflect.DeepEqual(got, v) {
			t.Fatalf("read %T: %v %v %v", v, got, found, err)
		}
	}
	size := uint64(reflect.TypeFor[time.Time]().Size())
	if _, charge, err := budgetSnapshot(now, size); err != nil || charge != size {
		t.Fatalf("static charge: %d %v", charge, err)
	}
	if _, _, err := budgetSnapshot(now, size-1); !errors.Is(err, ErrMemoryValueTooLarge) {
		t.Fatalf("undersized budget: %v", err)
	}
	// Equal instants need not be equal values: a custom zone, even at UTC+0,
	// carries a location object and may carry information about future DST.
	for _, zone := range []*time.Location{time.FixedZone("custom", 0), time.FixedZone("business", 8*60*60)} {
		at := now.In(zone)
		for _, v := range []any{at, event{At: at}, map[string]any{"event": at}} {
			if err := m.Set("event", v, 0); !errors.Is(err, ErrUnsupportedMemoryValue) {
				t.Fatalf("accepted unaccounted-for zone in %T: %v", v, err)
			}
		}
	}
	if got, found, err := m.Get("event"); err != nil || !found || !reflect.DeepEqual(got, map[string]any{"event": now}) {
		t.Fatalf("failed admission replaced existing value: %v %v %v", got, found, err)
	}
}
