package driver

import (
	"errors"
	"os"
	"os/exec"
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
	if _, charge, err := testMemoryBudget(size).snapshot(now); err != nil || charge != size {
		t.Fatalf("static charge: %d %v", charge, err)
	}
	if _, _, err := testMemoryBudget(size - 1).snapshot(now); !errors.Is(err, ErrMemoryValueTooLarge) {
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

func TestStrictMemoryConfiguredTimeLocationAdmission(t *testing.T) {
	const offset = 8 * 60 * 60
	trusted := time.FixedZone("Department", offset)
	other := time.FixedZone("Department", offset)
	at := time.Date(2026, 12, 5, 12, 34, 56, 789, trusted)
	size := uint64(reflect.TypeFor[time.Time]().Size())
	budget := MemoryBudget{MaxEntries: 4, MaxLocks: 1, MaxValueBytes: size, MaxBytes: size + memoryEntryCharge + 1}
	m, err := NewMemoryWithBudgetInLocation(budget, trusted)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Set("x", at, 0); err != nil {
		t.Fatalf("exact budget: %v", err)
	}
	if err := m.Update("x", 0, func(v any, ok bool) (any, bool, error) {
		if !ok || v != at {
			t.Fatalf("atomic read: %v, %v", v, ok)
		}
		return at.In(other), false, nil
	}); !errors.Is(err, ErrUnsupportedMemoryValue) {
		t.Fatalf("admitted equal-name different zone: %v", err)
	}
	if v, ok, err := m.Get("x"); err != nil || !ok || v != at {
		t.Fatalf("failed write lost timestamp: %v, %v, %v", v, ok, err)
	}
	budget.MaxValueBytes--
	m, err = NewMemoryWithBudgetInLocation(budget, trusted)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Set("x", at, 0); !errors.Is(err, ErrMemoryValueTooLarge) {
		t.Fatalf("undersized time budget: %v", err)
	}
	defaultMemory, err := NewMemoryWithBudget(MemoryBudget{MaxEntries: 4, MaxLocks: 1, MaxValueBytes: 4096, MaxBytes: 8192})
	if err != nil {
		t.Fatal(err)
	}
	if err = defaultMemory.Set("x", at, 0); !errors.Is(err, ErrUnsupportedMemoryValue) {
		t.Fatalf("default was widened: %v", err)
	}
}

func TestDefaultMemoryBudgetAcceptsLocalNow(t *testing.T) {
	now := time.Now()
	size := uint64(reflect.TypeFor[time.Time]().Size())
	budget := MemoryBudget{MaxEntries: 1, MaxLocks: 1, MaxValueBytes: size, MaxBytes: size + memoryEntryCharge + 1}
	m, err := NewMemoryWithBudget(budget)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Set("t", now, 0); err != nil {
		t.Fatalf("exact-size local timestamp: %v", err)
	}
	if v, ok, err := m.Get("t"); err != nil || !ok || v != now {
		t.Fatalf("lost location or monotonic reading: %#v, %v, %v", v, ok, err)
	}
	onlyUTC, err := NewMemoryWithBudgetInLocation(budget, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = onlyUTC.Set("t", now.UTC(), 0); err != nil {
		t.Fatalf("canonical UTC rejected: %v", err)
	}
	if now != now.UTC() {
		if err = onlyUTC.Set("t", now, 0); !errors.Is(err, ErrUnsupportedMemoryValue) {
			t.Fatalf("nil location admitted noncanonical time: %v", err)
		}
	}
	budget.MaxValueBytes--
	m, err = NewMemoryWithBudget(budget)
	if err != nil {
		t.Fatal(err)
	}
	if err = m.Set("t", now, 0); !errors.Is(err, ErrMemoryValueTooLarge) {
		t.Fatalf("undersized budget: %v", err)
	}
}

func TestDefaultMemoryBudgetDoesNotFollowTimeLocalReplacement(t *testing.T) {
	// Isolate the process-wide setting from other tests.
	const child = "THINKGO_TEST_REPLACE_BUDGET_TIME_LOCAL"
	if os.Getenv(child) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestDefaultMemoryBudgetDoesNotFollowTimeLocalReplacement$")
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("isolated test: %v\n%s", err, out)
		}
		return
	}
	budget := MemoryBudget{MaxEntries: 4, MaxLocks: 1, MaxValueBytes: 512, MaxBytes: 4096}
	original := time.Now()
	makeStore := func() *Memory {
		m, err := NewMemoryWithBudget(budget)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	first := makeStore()
	oldLocal := time.Local
	time.Local = time.FixedZone("replaced", 19800)
	defer func() { time.Local = oldLocal }()
	newNow := time.Now()
	for _, m := range []*Memory{first, makeStore()} {
		if err := m.Set("key", original, 0); err != nil {
			t.Fatalf("rejected original location after replacement: %v", err)
		}
		if err := m.Set("key", newNow, 0); !errors.Is(err, ErrUnsupportedMemoryValue) {
			t.Fatalf("admitted replacement: %v", err)
		}
		if got, ok, err := m.Get("key"); err != nil || !ok || got != original {
			t.Fatalf("original lost: %v, %v, %v", got, ok, err)
		}
	}
}
