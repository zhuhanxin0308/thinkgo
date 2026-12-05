package cache

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestGuardedTagFlushReclaimsOnlyOrphansOfNewerValue(t *testing.T) {
	for name, factory := range leaseTestBackends() {
		t.Run(name, func(t *testing.T) { assertTagFlushNewerOrphans(t, NewCache(nil, factory(t))) })
	}
}
func assertTagFlushNewerOrphans(t *testing.T, c *Cache) {
	t.Helper()
	d, release, err := c.driver()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, mixed := range []bool{false, true} {
		name := "orphan-only"
		if mixed {
			name = "mixed"
		}
		t.Run(name, func(t *testing.T) {
			key := "newer:" + name
			actual := "real:" + name
			orphan := "orphan:" + name
			if err := flushTestTags(t, c, actual).Set(key, "old"); err != nil {
				t.Fatal(err)
			}
			if err := d.Set(c.tagMetaKey(orphan), []string{key}, 0); err != nil {
				t.Fatal(err)
			}
			// The second writer's origin is beyond the Flush ticket. The earlier
			// real bidirectional edge survives; the stale forward-only edge cannot.
			if err := d.Set(key, newCacheValueEnvelope(1200, "new"), 0); err != nil {
				t.Fatal(err)
			}
			tags := []string{orphan}
			if mixed {
				tags = append(tags, actual)
			}
			if err := flushTestTags(t, c, tags...).Flush(); err != nil {
				t.Fatal(err)
			}
			if v, ok, err := c.Get(key); err != nil || !ok || v != "new" {
				t.Errorf("newer value not preserved: %v %t %v", v, ok, err)
			}
			if v, err := c.reverseTagsLockedContext(t.Context(), d, key); err != nil || !slices.Equal(v, []string{actual}) {
				t.Errorf("reverse proof changed: %v %v", v, err)
			}
			if v, err := c.tagMembersLockedContext(t.Context(), d, actual); err != nil || !slices.Equal(v, []string{key}) {
				t.Errorf("proven edge lost: %v %v", v, err)
			}
			if v, err := c.tagMembersLockedContext(t.Context(), d, orphan); err != nil || len(v) != 0 {
				t.Errorf("orphan forward edge left behind: %v %v", v, err)
			}
			if fence, err := c.readExactKeyInvalidation(t.Context(), d, key); err != nil || (fence > 0) != mixed {
				t.Errorf("incorrect proof publication for selected tags: %d %v", fence, err)
			}
		})
	}
}

func TestNewerOrphanCleanupRequiresSameLeaseAtCommit(t *testing.T) {
	for name, factory := range leaseTestBackends() {
		t.Run(name, func(t *testing.T) {
			d := factory(t)
			c := NewCache(nil, d)
			const key = "newer-orphan"
			if err := flushTestTags(t, c, "actual").Set(key, "old"); err != nil {
				t.Fatal(err)
			}
			if err := d.Set(c.tagMetaKey("orphan"), []string{key}, 0); err != nil {
				t.Fatal(err)
			}
			if err := d.Set(key, newCacheValueEnvelope(1200, "new"), 0); err != nil {
				t.Fatal(err)
			}
			barrier := &flushProofBarrier{flushProofReader: &flushProofReader{Driver: d, key: c.tagReverseKey(key)}, AtomicUpdater: d.(AtomicUpdater), TTLAtomicUpdater: d.(TTLAtomicUpdater), DistributedLocker: d.(DistributedLocker), LockRenewer: d.(LockRenewer), LockGuardedUpdater: d.(LockGuardedUpdater)}
			barrier.paused = func(ctx context.Context) {
				lease := ctx.Value(tagMutationLeaseKey{}).(tagMutationLease)
				if ok, err := d.(DistributedLocker).ReleaseLock(lease.key, lease.owner); err != nil || !ok {
					t.Fatalf("release prior lease: %t %v", ok, err)
				}
				if err := d.Set(c.fenceSequenceKey(), int64(1201), 0); err != nil {
					t.Fatal(err)
				}
				if err := flushTestTags(t, c, "actual", "orphan").Set(key, "new owner"); err != nil {
					t.Fatal(err)
				}
			}
			if err := flushTestTags(t, NewCache(nil, barrier), "orphan").Flush(); !errors.Is(err, ErrCacheLockLost) {
				t.Fatalf("stale owner: %v", err)
			}
			if v, ok, err := c.Get(key); err != nil || !ok || v != "new owner" {
				t.Fatalf("new owner data changed: %v %t %v", v, ok, err)
			}
			if m, err := c.tagMembersLockedContext(t.Context(), d, "orphan"); err != nil || !slices.Equal(m, []string{key}) {
				t.Fatalf("new owner's proven edge lost: %v %v", m, err)
			}
		})
	}
}
