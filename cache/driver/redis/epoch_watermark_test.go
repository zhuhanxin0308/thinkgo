package redis

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"
)

func TestEpochScopedWatermarkCapacityAndRetirement(t *testing.T) {
	client, tick := newEpochFixtureRedis(t)
	testEpochScopedWatermarkCapacityAndRetirement(t, client, tick)
}

func testEpochScopedWatermarkCapacityAndRetirement(t *testing.T, c *Redis, tick func(time.Duration)) {
	t.Helper()
	ctx := t.Context()
	view, err := c.pinStoreEpoch(ctx, "capacity")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), c.opTimeout)
		defer cancel()
		keys := c.client.Scan(cleanup, 0, redisScanPattern(view.anchor), 128).Iterator()
		for keys.Next(cleanup) {
			_ = c.client.Del(cleanup, keys.Val()).Err()
		}
	})
	old, err := c.issueEpochWritePermission(ctx, view, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := c.issueEpochWritePermission(ctx, view, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	scoped := context.WithValue(ctx, redisEpochContextKey{}, &redisEpochOperation{backend: c, view: view, permission: &writer})
	gen, err := c.allocateEpochGeneration(ctx, writer)
	if err != nil || gen <= 0 {
		t.Fatal(gen, err)
	}
	keys := make([]string, 16400)
	for i := range keys {
		keys[i] = fmt.Sprintf("catalog-%d", i)
	}
	if used, err := c.PublishEpochKeyInvalidation(scoped, keys, uint64(gen), "", ""); !used || err != nil {
		t.Fatal(used, err)
	}
	count, err := c.client.HLen(ctx, view.anchor).Result()
	if err != nil || count != int64(len(keys))+8 {
		t.Fatalf("unexpected field count: %d %v", count, err)
	}
	const preserved = "catalog-0"
	if err := redisEpochPermissionResult(queueEpochValue(ctx, c.client, writer, preserved, []byte(`"old physically present"`), false, false, 0, nil)); err != nil {
		t.Fatal(err)
	}
	if err := c.releaseEpochWritePermission(ctx, writer); err != nil {
		t.Fatal(err)
	}
	read := context.WithValue(ctx, redisEpochContextKey{}, &redisEpochOperation{backend: c, view: view})
	verify := func(key string, want uint64) {
		t.Helper()
		watermarks, used, err := c.ReadEpochKeyInvalidation(read, []string{key})
		if err != nil || !used || len(watermarks) != 1 || watermarks[0] != want {
			t.Fatalf("watermark of %q: %v %t %v", key, watermarks, used, err)
		}
	}
	if err := drainEpochExactMaintenance(ctx, c, view); err != nil {
		t.Fatal(err)
	}
	verify(keys[1], uint64(gen)) // a paused older writer still owns a valid permission
	if err := c.renewEpochWritePermission(ctx, old, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	tick(1100 * time.Millisecond)
	if err := drainEpochExactMaintenance(ctx, c, view); err != nil {
		t.Fatal(err)
	}
	verify(keys[1], uint64(gen)) // initial TTL is past, renewed ownership remains
	tick(1 * time.Second)
	if err := drainEpochExactMaintenance(ctx, c, view); err != nil {
		t.Fatal(err)
	}
	verify(keys[1], 0)
	verify(preserved, uint64(gen)) // do not expose a physically present invalidated value
	if _, err := c.client.HGet(ctx, view.anchor, "permit:"+old.ticket).Result(); err == nil {
		t.Fatal("retained expired receipt")
	}
	if raw, err := c.client.HGet(ctx, view.anchor, "sequence").Result(); err != nil || raw != strconv.FormatInt(gen, 10) {
		t.Fatal(raw, err)
	}
}

// Execute production maintenance pages without sleeping for the fair-use
// interval between requests; never substitute a different collector in tests.
func drainEpochExactMaintenance(ctx context.Context, c *Redis, view redisEpochView) error {
	state := epochMaintenanceState{id: view.id}
	for range 4096 {
		if err := c.epochExactCleanupStep(ctx, view, &state); err != nil {
			return err
		}
		if state.phase == 0 {
			return nil
		}
	}
	return fmt.Errorf("Redis epoch maintenance exceeded test page budget")
}
