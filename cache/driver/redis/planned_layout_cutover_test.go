package redis

import (
	"maps"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/zhuhanxin0308/thinkgo/v3/cache"
)

// Exercise the documented stop-and-drain rollout via public config and Cache
// methods only; this is not a test of in-place repair or online migration.
func TestPlannedRedisLayoutColdCutover(t *testing.T) {
	s := miniredis.RunT(t)
	port, err := strconv.Atoi(s.Port())
	if err != nil {
		t.Fatal(err)
	}
	testPlannedRedisLayoutColdCutover(t, map[string]any{"host": s.Host(), "port": port}, "cutover:")
}

func testPlannedRedisLayoutColdCutover(t *testing.T, connection map[string]any, prefix string) {
	t.Helper()
	open := func(t *testing.T, namespace, layout string) *cache.Cache {
		t.Helper()
		cfg := maps.Clone(connection)
		cfg["prefix"] = namespace
		// An omitted key tests the actual default, not an explicit "legacy".
		if layout != "" {
			cfg["key_layout"] = layout
		}
		d, err := NewRedis(cfg)
		if err != nil {
			t.Fatal(err)
		}
		c := cache.NewCache(nil, d)
		t.Cleanup(func() {
			if err := c.Close(); err != nil {
				t.Error(err)
			}
		})
		return c
	}
	const key = "invoice"
	write := func(t *testing.T, c *cache.Cache, value string) {
		t.Helper()
		if err := c.Set(key, value, time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	read := func(t *testing.T, c *cache.Cache, want string) {
		t.Helper()
		got, found, err := c.Get(key)
		if err != nil || found != (want != "") || (found && got != want) {
			t.Fatalf("Get(%q) = %v, %t, %v; want %q (empty denotes miss)", key, got, found, err, want)
		}
	}
	locks := func(t *testing.T, a, b *cache.Cache) {
		t.Helper()
		first, err := a.Lock("invoice-lock", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		second, err := b.Lock("invoice-lock", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := first.Acquire(); err != nil || !ok {
			t.Fatalf("first acquire: %t, %v", ok, err)
		}
		if ok, err := second.Acquire(); err != nil || ok {
			t.Fatalf("contender acquire while held: %t, %v", ok, err)
		}
		if ok, err := first.Release(); err != nil || !ok {
			t.Fatalf("release: %t, %v", ok, err)
		}
		if ok, err := second.Acquire(); err != nil || !ok {
			t.Fatalf("reacquire: %t, %v", ok, err)
		}
		if ok, err := second.Release(); err != nil || !ok {
			t.Fatalf("final release: %t, %v", ok, err)
		}
	}
	drain := func(t *testing.T, clients ...*cache.Cache) {
		t.Helper()
		for _, c := range clients {
			if err := c.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct{ name, layout string }{{"DefaultLegacy", ""}, {"IsolatedV1", "isolated-v1"}} {
		t.Run(tc.name, func(t *testing.T) {
			ns := prefix + tc.name + ":"
			peer := open(t, ns+"neighbor:", "isolated-v1")
			write(t, peer, "neighbor-before")
			oldA, oldB := open(t, ns+"orders:", tc.layout), open(t, ns+"orders:", tc.layout)
			write(t, oldA, "old")
			read(t, oldB, "old")
			locks(t, oldA, oldB)
			drain(t, oldA, oldB)

			// The configured prefix is unchanged: isolation of the new
			// namespace must come from the layout change itself.
			newA, newB := open(t, ns+"orders:", "isolated-v2"), open(t, ns+"orders:", "isolated-v2")
			read(t, newA, "")
			write(t, newA, "new")
			read(t, newB, "new")
			locks(t, newA, newB)
			read(t, peer, "neighbor-before")
			write(t, peer, "neighbor-after")
			drain(t, newA, newB)
			// All active writers are stopped. Read the old namespace offline;
			// the cutover must not have mutated it. Do not use it for rollback.
			offlineOld := open(t, ns+"orders:", tc.layout)
			read(t, offlineOld, "old")
			drain(t, offlineOld)

			// The old layout retains its old data. A fresh rollback prefix
			// deliberately avoids restoring that obsolete cache to service.
			backA, backB := open(t, ns+"rollback:", tc.layout), open(t, ns+"rollback:", tc.layout)
			read(t, backA, "")
			write(t, backA, "rolled-back")
			read(t, backB, "rolled-back")
			locks(t, backA, backB)
			read(t, peer, "neighbor-after")
		})
	}
}
