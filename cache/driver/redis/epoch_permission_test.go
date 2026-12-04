package redis

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newEpochFixtureRedis(t *testing.T) (*Redis, func(time.Duration)) {
	t.Helper()
	server := miniredis.RunT(t)
	port, err := strconv.Atoi(server.Port())
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewRedis(map[string]any{"host": server.Host(), "port": port, "prefix": "epoch"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client, server.FastForward
}

func TestEpochPermissionLifecycle(t *testing.T) {
	c, tick := newEpochFixtureRedis(t)
	testEpochPermissionLifecycle(t, c, tick)
}

func testEpochPermissionLifecycle(t *testing.T, c *Redis, tick func(time.Duration)) {
	t.Helper()
	ctx := t.Context()
	first, err := c.pinStoreEpoch(ctx, "商店 A")
	if err != nil {
		t.Fatal(err)
	}
	neighbor, err := c.pinStoreEpoch(ctx, "商店 B")
	if err != nil || neighbor.anchor == first.anchor {
		t.Fatal(neighbor, err)
	}
	keep := func(view redisEpochView, key, want string) {
		t.Helper()
		value, found, err := c.readEpochValue(ctx, view, key)
		if err != nil || found != (want != "") || (found && value != want) {
			t.Fatalf("value=%v found=%t err=%v want=%q", value, found, err, want)
		}
	}
	save := func(permit redisEpochWritePermission, key, quotedValue string, remove bool, expiry *time.Time) error {
		return redisEpochPermissionResult(queueEpochValue(ctx, c.client, permit, key, []byte(quotedValue), remove, false, 0, expiry))
	}
	permission := func(v redisEpochView, ttl time.Duration) redisEpochWritePermission {
		t.Helper()
		p, err := c.issueEpochWritePermission(ctx, v, ttl)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), c.opTimeout)
			defer cancel()
			if err := c.client.Del(cleanup, p.ticket).Err(); err != nil {
				t.Error(err)
			}
		})
		return p
	}
	initial := permission(first, time.Second)
	other := permission(neighbor, time.Second)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), c.opTimeout)
		defer cancel()
		if err := c.client.Del(cleanup, first.anchor, neighbor.anchor, first.dataKey("item"), neighbor.dataKey("item")).Err(); err != nil {
			t.Error(err)
		}
	})
	if err := save(initial, "item", `"committed"`, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := save(other, "item", `"neighbor"`, false, nil); err != nil {
		t.Fatal(err)
	}
	short := permission(first, 100*time.Millisecond)
	if err := c.renewEpochWritePermission(ctx, short, time.Second); err != nil {
		t.Fatal(err)
	}
	tick(110 * time.Millisecond)
	if err := save(short, "renewed", `"renewed"`, false, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), c.opTimeout)
		defer cancel()
		_ = c.client.Del(cleanup, first.dataKey("renewed")).Err()
	})
	expired := permission(first, 10*time.Millisecond)
	tick(20 * time.Millisecond)
	past := time.Now().Add(-time.Minute)
	for _, err := range []error{
		save(expired, "item", `"expired write"`, false, nil),
		save(expired, "item", `"old rollback"`, false, &past),
		save(expired, "item", "", true, nil),
		c.renewEpochWritePermission(ctx, expired, time.Second),
	} {
		if !errors.Is(err, ErrRedisWritePermissionLost) {
			t.Fatalf("expired permission accepted: %v", err)
		}
	}
	keep(first, "item", "committed")

	// Simulate ordinary loss of this fixture's control record, with committed
	// data and an in-flight permission still present.
	if err := c.client.Del(ctx, first.anchor).Err(); err != nil {
		t.Fatal(err)
	}
	refreshed, err := c.pinStoreEpoch(ctx, "商店 A")
	if err != nil || refreshed.id == first.id {
		t.Fatal(refreshed, err)
	}
	keep(refreshed, "item", "")
	keep(neighbor, "item", "neighbor")
	if _, err := c.issueEpochWritePermission(ctx, first, time.Second); !errors.Is(err, ErrRedisWritePermissionLost) {
		t.Fatalf("renewed expired view: %v", err)
	}
	if err := save(short, "item", `"stale"`, false, nil); !errors.Is(err, ErrRedisWritePermissionLost) {
		t.Fatalf("stale write accepted: %v", err)
	}
	if err := c.releaseEpochWritePermission(ctx, short); !errors.Is(err, ErrRedisWritePermissionLost) {
		t.Fatalf("stale cleanup accepted: %v", err)
	}
	if _, _, err := c.readEpochValue(ctx, first, "item"); !errors.Is(err, ErrRedisWritePermissionLost) {
		t.Fatalf("read old epoch: %v", err)
	}
	recovered := permission(refreshed, time.Second)
	if err := save(recovered, "item", `"recovered"`, false, nil); err != nil {
		t.Fatal(err)
	}
	keep(refreshed, "item", "recovered")
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), c.opTimeout)
		defer cancel()
		_ = c.client.Del(cleanup, refreshed.dataKey("item")).Err()
	})
	if err := c.releaseEpochWritePermission(ctx, recovered); err != nil {
		t.Fatal(err)
	}
	if err := save(recovered, "item", `"retired"`, false, nil); !errors.Is(err, ErrRedisWritePermissionLost) {
		t.Fatalf("released permission still active: %v", err)
	}
	keep(refreshed, "item", "recovered")
}

func TestEpochPermissionGuardRunsInsideWatchCommit(t *testing.T) {
	c, tick := newEpochFixtureRedis(t)
	view, err := c.pinStoreEpoch(t.Context(), "scope")
	if err != nil {
		t.Fatal(err)
	}
	permission, err := c.issueEpochWritePermission(t.Context(), view, 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	err = c.client.Watch(ctx, func(tx *redis.Tx) error {
		tick(20 * time.Millisecond)
		var write *redis.Cmd
		if _, err := tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			write = queueEpochValue(ctx, pipe, permission, "item", []byte(`"late"`), false, false, 0, nil)
			return nil
		}); err != nil {
			return err
		}
		return redisEpochPermissionResult(write)
	}, view.dataKey("item"))
	if !errors.Is(err, ErrRedisWritePermissionLost) {
		t.Fatal(err)
	}
	if value, found, err := c.readEpochValue(ctx, view, "item"); err != nil || found {
		t.Fatal(value, found, err)
	}
}
