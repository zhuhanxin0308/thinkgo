package cache

import (
	"context"
	"errors"
	"testing"

	cacheDriver "github.com/zhuhanxin0308/thinkgo/v3/cache/driver"
)

func TestFlushDropsCoveredPhysicalScopeBuckets(t *testing.T) {
	file, err := cacheDriver.NewFile(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, driver := range map[string]Driver{"memory": cacheDriver.NewMemory(), "file": file} {
		t.Run(name, func(t *testing.T) {
			assertCoveredScopeCleanup(t, NewCache(nil, driver), driver)
		})
	}
}

func assertCoveredScopeCleanup(t *testing.T, c *Cache, driver Driver) {
	t.Helper()
	if err := c.Forget("cart"); err != nil {
		t.Fatal(err)
	}
	if err := c.ClearPrefix("news:"); err != nil {
		t.Fatal(err)
	}
	buckets := []string{c.keyInvalidationBucketKey(keyInvalidationBucket("cart")), c.scopedInvalidationKey()}
	for _, k := range buckets {
		if _, ok, err := driver.Get(k); err != nil || !ok {
			t.Fatalf("missing scope before Flush: found=%t err=%v", ok, err)
		}
	}
	if err := c.Flush(); err != nil {
		t.Fatal(err)
	}
	for _, k := range buckets {
		if _, ok, err := driver.Get(k); err != nil || ok {
			t.Errorf("covered scope bucket remains on backend: found=%t err=%v", ok, err)
		}
	}
	if fence, err := c.currentInvalidationGeneration(context.Background(), driver); err != nil || fence == 0 {
		t.Fatalf("global fence lost: %d %v", fence, err)
	}
}

type interruptedScopeSweep struct {
	*cacheDriver.Memory
	fail error
}

func (d *interruptedScopeSweep) ClearPrefixIfContext(ctx context.Context, prefix string, match func(string) bool, remove func(interface{}) (bool, error)) error {
	if d.fail != nil {
		return d.fail
	}
	return d.Memory.ClearPrefixIfContext(ctx, prefix, match, remove)
}

func TestFailedFlushKeepsExactAndPrefixProofUntilRetry(t *testing.T) {
	d := &interruptedScopeSweep{Memory: cacheDriver.NewMemory()}
	c := NewCache(nil, d)
	ctx := context.Background()
	if err := c.Forget("cart"); err != nil {
		t.Fatal(err)
	}
	if err := c.ClearPrefix("news:"); err != nil {
		t.Fatal(err)
	}
	d.fail = errors.New("interrupted sweep")
	if err := c.Flush(); !errors.Is(err, d.fail) {
		t.Fatalf("physical failure hidden: %v", err)
	}
	if g, err := c.readExactKeyInvalidation(ctx, d, "cart"); err != nil || g == 0 {
		t.Fatalf("exact proof discarded: %d %v", g, err)
	}
	raw, found, err := d.Get(c.scopedInvalidationKey())
	if err != nil {
		t.Fatal(err)
	}
	scopes, err := scopeWatermarks(raw, found)
	if err != nil || scopes["prefix:news:"] == nil {
		t.Fatalf("prefix proof discarded: %v %v", scopes, err)
	}
	if fence, err := c.currentInvalidationGeneration(ctx, d); err != nil || fence == 0 {
		t.Fatalf("global fence not published before the sweep: %d %v", fence, err)
	}
	d.fail = nil
	if err := c.Flush(); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{c.keyInvalidationBucketKey(keyInvalidationBucket("cart")), c.scopedInvalidationKey()} {
		if _, ok, err := d.Get(k); err != nil || ok {
			t.Fatalf("successful retry did not reclaim covered bucket: found=%v err=%v", ok, err)
		}
	}
}
