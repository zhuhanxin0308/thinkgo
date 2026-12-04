package redis

import (
	"context"
	"encoding/json"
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

// Exercise the same public rollback with the in-process and native Redis fixtures.
func TestEpochFacadeIntegerBatchRollback(t *testing.T) {
	testEpochFacadeIntegerBatchRollback(t, newEpochCoverageStore(t))
}

func testEpochFacadeIntegerBatchRollback(t *testing.T, driver *Redis) {
	t.Helper()
	c := cache.NewCache(nil, driver)
	const initial int64 = 1 << 60
	const wide = json.Number("18446744073709551617")
	if err := c.SetMany(map[string]any{"a": initial, "b": wide}, time.Hour); err != nil {
		t.Fatal(err)
	}
	// Make the receipt and origin distinct as well as retaining the int64 type.
	if got, err := c.Inc("a", 1); err != nil || got != initial+1 {
		t.Fatal(got, err)
	}
	encodeErr := errors.New("cannot serialize last entry")
	err := c.SetMany(map[string]any{
		"a": "changed", "b": "changed",
		"z": afterMarshalingPause(func() ([]byte, error) {
			// Make a preflight-only failure incapable of passing this test.
			if v, found, err := c.Get("b"); err != nil || !found || v != "changed" {
				t.Errorf("before rollback: b=%v found=%t err=%v", v, found, err)
			}
			return nil, encodeErr
		}),
	}, time.Minute)
	if !errors.Is(err, encodeErr) || errors.Is(err, cache.ErrCacheLockLost) {
		t.Fatalf("batch error: %v", err)
	}
	for key, want := range map[string]any{"a": initial + 1, "b": wide} {
		if got, found, err := c.Get(key); err != nil || !found || got != want {
			t.Errorf("Get(%q) after rollback: %v (%T), found=%t err=%v", key, got, got, found, err)
		}
		if found, err := c.Has(key); err != nil || !found {
			t.Errorf("Has(%q) after rollback: found=%t err=%v", key, found, err)
		}
	}
	if got, err := c.GetMany([]string{"a", "b", "z"}); err != nil || len(got) != 2 || got["a"] != initial+1 || got["b"] != wide {
		t.Errorf("GetMany after rollback: %v, err=%v", got, err)
	}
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
