package cache

import (
	"errors"
	"testing"

	cacheDriver "github.com/zhuhanxin0308/thinkgo/v3/cache/driver"
)

// A value known to predate ticket allocation cannot be a concurrent post-Forget replacement.
func TestForgetRejectsPreexistingCommitOnSequenceRewind(t *testing.T) {
	assertForgetRejectsPreexistingCommit(t, NewCache(nil, cacheDriver.NewMemory()))
}

func assertForgetRejectsPreexistingCommit(t *testing.T, c *Cache) {
	t.Helper()
	d, release, err := c.driver()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, tc := range []struct {
		name           string
		commit, origin uint64
		prior          int64
	}{{"equal", 1, 1, 0}, {"ahead", 3, 3, 0}, {"distinct-origin", 3, 1, 0}, {"equal-commit", 3, 1, 2}} {
		t.Run(tc.name, func(t *testing.T) {
			key := "forget-rewind:" + tc.name
			if err := d.Set(key, newAtomicCacheValueEnvelope(tc.commit, tc.origin, "keep"), 0); err != nil {
				t.Fatal(err)
			}
			if err := d.Delete(c.fenceSequenceKey()); err != nil {
				t.Fatal(err)
			}
			if tc.prior != 0 {
				if err := d.Set(c.fenceSequenceKey(), tc.prior, 0); err != nil {
					t.Fatal(err)
				}
			}
			if err := c.Forget(key); !errors.Is(err, ErrCacheLockLost) {
				t.Errorf("expected ticket rejection, got %v", err)
			}
			if g, err := c.readExactKeyInvalidation(t.Context(), d, key); err != nil || g != 0 {
				t.Errorf("stale ticket published: %d %v", g, err)
			}
			if value, ok, err := c.Get(key); err != nil || !ok || value != "keep" {
				t.Errorf("preexisting data changed: %v %t %v", value, ok, err)
			}
			if err := d.Set(c.fenceSequenceKey(), int64(tc.commit), 0); err != nil {
				t.Fatal(err)
			}
			if err := c.Forget(key); err != nil {
				t.Fatalf("fresh ticket failed: %v", err)
			}
			if _, ok, err := c.Get(key); err != nil || ok {
				t.Fatalf("fresh forget left value: %t %v", ok, err)
			}
		})
	}
}

func TestForgetDoesNotRejectPostReservationWriter(t *testing.T) {
	d := cacheDriver.NewMemory()
	const key = "post-reservation"
	c := NewCache(nil, d)
	if err := c.Set(key, "before"); err != nil {
		t.Fatal(err)
	}
	wrapped := &reorderedAtomicDriver{Driver: d, target: c.keyInvalidationBucketKey(keyInvalidationBucket(key))}
	wrapped.before = func() {
		if err := c.Set(key, "after"); err != nil {
			t.Fatal(err)
		}
	}
	if err := NewCache(nil, wrapped).Forget(key); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := c.Get(key); err != nil || !ok || got != "after" {
		t.Fatalf("newer writer lost: %v %t %v", got, ok, err)
	}
}
