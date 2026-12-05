package cache

import (
	"context"
	"errors"
	"testing"
	"time"

	cacheDriver "github.com/zhuhanxin0308/thinkgo/v3/cache/driver"
)

// Only explicit reads of the bucket are counted: the atomic callback must still
// inspect its actual value, including when another writer advances it.
type publicationCounter struct {
	*cacheDriver.Memory
	key         string
	bucketReads int
}

func (d *publicationCounter) Get(key string) (interface{}, bool, error) {
	if key == d.key {
		d.bucketReads++
	}
	return d.Memory.Get(key)
}
func TestSingleKeyPublicationUsesAtomicReadAndPreservesNewerWatermark(t *testing.T) {
	d := &publicationCounter{Memory: cacheDriver.NewMemory()}
	c := NewCache(nil, d)
	const key = "account:42"
	d.key = c.keyInvalidationBucketKey(keyInvalidationBucket(key))
	if err := d.Set(d.key, map[string]interface{}{keyInvalidationScope(key): "31"}, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := c.publishKeyInvalidation(context.Background(), d, []string{key}, 19, tagMutationLease{}); err != nil {
		t.Fatal(err)
	}
	if d.bucketReads != 0 {
		t.Errorf("single-bucket publication made %d redundant explicit reads", d.bucketReads)
	}
	if g, err := c.readExactKeyInvalidation(t.Context(), d, key); err != nil || g != 31 {
		t.Errorf("newer receipt overwritten: %d, %v", g, err)
	}
	if err := d.Set(d.key, "corrupt", 0); err != nil {
		t.Fatal(err)
	}
	if err := c.publishKeyInvalidation(t.Context(), d, []string{key}, 40, tagMutationLease{}); !errors.Is(err, ErrCacheFenceUnavailable) {
		t.Fatalf("corrupt bucket silently accepted: %v", err)
	}
	raw, ok, err := d.Memory.Get(d.key)
	if err != nil || !ok || raw != "corrupt" {
		t.Fatalf("corrupt bucket was overwritten: %v %t %v", raw, ok, err)
	}
}
