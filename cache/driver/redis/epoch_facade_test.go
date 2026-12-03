package redis

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/cache"
)

type afterMarshalingPause func() ([]byte, error)

func (m afterMarshalingPause) MarshalJSON() ([]byte, error) { return m() }

func TestEpochFacadeExpiredUpdateAndRollback(t *testing.T) {
	client, tick := newEpochFixtureRedis(t)
	client.epochProfile = true
	manager := cache.NewCache(nil, client)
	if err := manager.Set("a", "prior", time.Hour); err != nil {
		t.Fatal(err)
	}
	assertValue := func(key, want string) {
		t.Helper()
		value, found, err := manager.Get(key)
		if err != nil || found != (want != "") || (found && value != want) {
			t.Fatalf("%q: value=%v found=%t error=%v want=%q", key, value, found, err, want)
		}
	}
	assertValue("a", "prior")

	err := manager.Update("a", time.Hour, func(value any, found bool) (any, bool, error) {
		if value != "prior" || !found {
			t.Fatalf("wrong update snapshot: %v %t", value, found)
		}
		tick(redisEpochOperationTTL + time.Second)
		return "too late", false, nil
	})
	if !errors.Is(err, ErrRedisWritePermissionLost) {
		t.Fatalf("expired update: %v", err)
	}
	assertValue("a", "prior")

	encodeErr := errors.New("normal business serialization failure")
	err = manager.SetMany(map[string]any{
		"a": "valid first commit",
		"z": afterMarshalingPause(func() ([]byte, error) {
			tick(redisEpochOperationTTL + time.Second)
			return nil, encodeErr
		}),
	}, time.Hour)
	if !errors.Is(err, ErrRedisWritePermissionLost) || !errors.Is(err, encodeErr) {
		t.Fatalf("expired rollback: %v", err)
	}
	assertValue("a", "valid first commit")
	assertValue("z", "")
}

func TestEpochFacadeScopedClearAndColdStart(t *testing.T) {
	client, _ := newEpochFixtureRedis(t)
	testEpochFacadeScopedClearAndColdStart(t, client)
}

func testEpochFacadeScopedClearAndColdStart(t *testing.T, client *Redis) {
	t.Helper()
	client.epochProfile = true
	parent, err := cache.NewNamespaceDriver(client, "tenant-A", "")
	if err != nil {
		t.Fatal(err)
	}
	child, err := cache.NewNamespaceDriver(parent, "orders", "")
	if err != nil {
		t.Fatal(err)
	}
	top, sub := cache.NewCache(nil, parent), cache.NewCache(nil, child)
	const k = "doc:__thinkgo_lock__:intro"
	value := func(c *cache.Cache, key, want string) {
		t.Helper()
		got, found, err := c.Get(key)
		if err != nil || found != (want != "") || (found && got != want) {
			t.Fatalf("%q value=%v found=%t err=%v want=%q", key, got, found, err, want)
		}
	}
	for _, c := range []*cache.Cache{top, sub} {
		if err := c.Set(k, "data", time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	if err := top.ClearPrefix("doc:"); err != nil {
		t.Fatal(err)
	}
	value(top, k, "")
	value(sub, k, "data")
	if err := top.Set(k, "later", time.Minute); err != nil {
		t.Fatal(err)
	}
	epochKey := cacheFenceMetadataPrefix + "default:sequence"
	ctx, end, err := parent.BeginCacheEpochOperation(t.Context(), epochKey, false)
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	view, ok := client.epochOperation(ctx)
	if !ok {
		t.Fatal("missing epoch view")
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), client.opTimeout)
		defer cancel()
		// The test owns a unique Redis prefix; retire its raw control and data.
		keys := client.client.Scan(cleanup, 0, redisScanPattern(redisIsolatedRoot(client.prefix)+"e:"), 128).Iterator()
		for keys.Next(cleanup) {
			if err := client.client.Del(cleanup, keys.Val()).Err(); err != nil {
				t.Error(err)
				break
			}
		}
		if err := keys.Err(); err != nil {
			t.Error(err)
		}
	})
	if err := client.client.Del(t.Context(), view.view.anchor).Err(); err != nil {
		t.Fatal(err)
	}
	value(top, k, "")
	value(sub, k, "data")
	if _, _, err := top.GetContext(ctx, k); !errors.Is(err, cache.ErrCacheLockLost) {
		t.Fatalf("old store view is readable: %v", err)
	}
	if err := top.Set(k, "recovered", time.Minute); err != nil {
		t.Fatal(err)
	}
	value(top, k, "recovered")
	if err := top.Flush(); err != nil {
		t.Fatal(err)
	}
	value(top, k, "")
	value(sub, k, "data")
}
