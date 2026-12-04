package redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/zhuhanxin0308/thinkgo/v3/cache"
)

func newEpochCoverageStore(t *testing.T) *Redis {
	t.Helper()
	s := miniredis.RunT(t)
	port, err := strconv.Atoi(s.Port())
	if err != nil {
		t.Fatal(err)
	}
	d, err := NewRedis(map[string]any{"host": s.Host(), "port": port, "key_layout": "isolated-v2", "prefix": "public:"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Error(err)
		}
	})
	return d
}

func TestEpochScopePromotionDoesNotGiveParentWriteAccess(t *testing.T) {
	d := newEpochCoverageStore(t)
	ctx := t.Context()
	if err := d.Set("data", "raw", 0); !errors.Is(err, ErrRedisEpochFacadeRequired) {
		t.Fatalf("unscoped write: %v", err)
	}
	parent, endParent, err := d.BeginCacheEpochOperation(ctx, "one", false)
	if err != nil {
		t.Fatal(err)
	}
	defer endParent()
	if !d.CacheEpochReadNeedsVerification(parent) || d.CacheEpochReadNeedsVerification(ctx) {
		t.Fatal("read verification did not distinguish scoped and unscoped calls")
	}
	if _, _, err := d.BeginCacheEpochOperation(parent, "two", true); err == nil {
		t.Fatal("cross-store promotion was accepted")
	}
	write, endWrite, err := d.BeginCacheEpochOperation(parent, "one", true)
	if err != nil {
		t.Fatal(err)
	}
	defer endWrite()
	if id := d.CacheEpochIdentity(write); id == "" || id != d.CacheEpochIdentity(parent) {
		t.Fatal("promotion must preserve the pinned epoch")
	}
	if err := d.SetContext(parent, "data", "forbidden", 0); !errors.Is(err, ErrRedisWritePermissionLost) {
		t.Fatalf("read parent gained a write receipt: %v", err)
	}
	_, endChild, err := d.BeginCacheEpochOperation(write, "one", true)
	if err != nil {
		t.Fatal(err)
	}
	endChild() // A nested borrower cannot release the outer receipt.
	const control = cacheFenceMetadataPrefix + "one:test"
	if err := d.SetContext(write, control, "control", time.Minute); !errors.Is(err, ErrInvalidDriverTTL) {
		t.Fatalf("control record accepted a finite TTL: %v", err)
	}
	for key, want := range map[string]string{control: "control", "data": "value"} {
		if err := d.SetContext(write, key, want, 0); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]any{control: "control", "data": "value"}
	for _, op := range []context.Context{write, parent} {
		got, err := d.GetManyContext(op, []string{"missing", control, "data", control})
		if err != nil || !maps.Equal(got, want) {
			t.Fatalf("batch must skip misses and preserve control/data: %v %v", got, err)
		}
	}
	if err := d.DeleteContext(write, control); err != nil {
		t.Fatal(err)
	}
	endWrite()
	endWrite() // Closing twice must not alter the still-open reader.
	if !errors.Is(write.Err(), context.Canceled) || parent.Err() != nil {
		t.Fatalf("closing promoted writer cancelled wrong scope: %v %v", write.Err(), parent.Err())
	}
	if present, err := d.HasContext(parent, control); err != nil || present {
		t.Fatalf("deleted control: %t %v", present, err)
	}
	if value, found, err := d.GetContext(parent, "data"); err != nil || !found || value != "value" {
		t.Fatalf("surviving parent read: %v %t %v", value, found, err)
	}
}

func TestEpochLeaseOwnerGuardsUpdatesAndInvalidations(t *testing.T) {
	d := newEpochCoverageStore(t)
	write, end, err := d.BeginCacheEpochOperation(t.Context(), "store", true)
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	const key, lock, owner = "item", "catalog", "first"
	if ok, err := d.AcquireLockContext(write, lock, owner, time.Minute); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := d.RenewLockContext(write, lock, "other", time.Minute); err != nil || ok {
		t.Fatalf("foreign lock renewal: %t %v", ok, err)
	}
	if ok, err := d.RenewLockContext(write, lock, owner, time.Minute); err != nil || !ok {
		t.Fatal(ok, err)
	}
	held := d.BindCacheEpochTagLock(write, lock, owner)
	commit := func(any, bool) (any, bool, error) { return "owned", false, nil }
	if ok, err := d.UpdateIfLockOwnerContext(write, key, 0, lock, owner, commit); err != nil || !ok {
		t.Fatalf("owner commit: %t %v", ok, err)
	}
	if ok, err := d.ReleaseLockContext(write, lock, owner); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := d.AcquireLockContext(write, lock, "second", time.Minute); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := d.ReleaseLockContext(write, lock, owner); err != nil || ok {
		t.Fatalf("stale owner release: %t %v", ok, err)
	}
	called := false
	if ok, err := d.UpdateIfLockOwnerContext(write, key, 0, lock, owner, func(any, bool) (any, bool, error) {
		called = true
		return "not owned", false, nil
	}); err != nil || ok || called {
		t.Fatalf("stale owner update: %t called=%t err=%v", ok, called, err)
	}
	if used, err := d.PublishEpochKeyInvalidation(held, []string{key}, 2, "", ""); !used || !errors.Is(err, ErrRedisWritePermissionLost) {
		t.Fatalf("stale bound owner published: %t %v", used, err)
	}
	if used, err := d.PublishEpochKeyInvalidation(write, []string{key}, 2, lock, "second"); !used || err != nil {
		t.Fatal(used, err)
	}
	if got, used, err := d.ReadEpochKeyInvalidation(write, []string{key, "other"}); !used || err != nil || !slices.Equal(got, []uint64{2, 0}) {
		t.Fatalf("wrong watermark after handoff: %v %t %v", got, used, err)
	}
	if v, ok, err := d.GetContext(write, key); err != nil || !ok || v != "owned" {
		t.Fatalf("successor or stale owner changed physical value: %v %t %v", v, ok, err)
	}
}

func TestEpochSweepRetiresOnlyRecognizedOldKeys(t *testing.T) {
	d := newEpochCoverageStore(t)
	ctx := t.Context()
	old, err := d.pinStoreEpoch(ctx, "one")
	if err != nil {
		t.Fatal(err)
	}
	neighbor, err := d.pinStoreEpoch(ctx, "two")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.client.Del(ctx, old.anchor).Err(); err != nil {
		t.Fatal(err)
	}
	now, err := d.pinStoreEpoch(ctx, "one")
	if err != nil || old.id == now.id {
		t.Fatalf("expected new generation: %v", err)
	}
	remove := []string{old.dataKey("item"), old.lockKey("item"), old.anchor + ":ticket:" + old.id + ":item"}
	keep := []string{now.dataKey("item"), now.lockKey("item"), neighbor.dataKey("item"),
		old.anchor + ":foreign:" + old.id + ":item", old.anchor + ":data:short:item"}
	for _, keys := range [][]string{remove, keep} {
		for _, k := range keys {
			if err := d.client.Set(ctx, k, "sentinel", 0).Err(); err != nil {
				t.Fatal(err)
			}
		}
	}
	state := epochMaintenanceState{id: now.id}
	for range 16 {
		if err := d.epochCleanupStep(ctx, now, &state); err != nil {
			t.Fatal(err)
		}
		if state.oldCursor == 0 {
			break
		}
	}
	if state.oldCursor != 0 {
		t.Fatal("cleanup did not finish scanning the test store")
	}
	if count, err := d.client.Exists(ctx, remove...).Result(); err != nil || count != 0 {
		t.Fatalf("recognized old keys remain: %d %v", count, err)
	}
	if count, err := d.client.Exists(ctx, keep...).Result(); err != nil || count != int64(len(keep)) {
		t.Fatalf("swept current, neighboring, or unrecognized keys: %d %v", count, err)
	}
}

func TestEpochMaintenanceAdmissionPreservesActiveScopes(t *testing.T) {
	d := newEpochCoverageStore(t)
	view, err := d.pinStoreEpoch(t.Context(), "arrival")
	if err != nil {
		t.Fatal(err)
	}
	// Model other workers while their maintenance steps are in flight. The new
	// scope must neither evict their resume cursors nor allocate beyond the cap.
	d.epochGC = make(map[string]*epochMaintenanceState)
	for i := range maxEpochMaintenanceScopes {
		d.epochGC[fmt.Sprint(i)] = &epochMaintenanceState{running: true}
	}
	d.tickEpochMaintenance(t.Context(), view)
	if _, inserted := d.epochGC[view.anchor]; inserted || len(d.epochGC) != maxEpochMaintenanceScopes {
		t.Fatal("active maintenance state was displaced")
	}
	// With two idle entries, only the older one is replaceable.
	d.epochGC["0"].running = false
	d.epochGC["1"].running = false
	d.epochGC["1"].last = time.Unix(2, 0)
	d.tickEpochMaintenance(t.Context(), view)
	added := d.epochGC[view.anchor]
	if d.epochGC["0"] != nil || d.epochGC["1"] == nil || added == nil || added.running || added.id != view.id || len(d.epochGC) != maxEpochMaintenanceScopes {
		t.Fatal("expected oldest idle scope to make room")
	}
}

func TestEpochVersionVerificationAcrossBatchBoundary(t *testing.T) {
	d := newEpochCoverageStore(t)
	ctx := t.Context()
	facade := cache.NewCache(nil, d)
	if err := facade.Set("one", "value", time.Minute); err != nil {
		t.Fatal(err)
	}
	const scope = cacheFenceMetadataPrefix + "default:sequence"
	read, end, err := d.BeginCacheEpochOperation(ctx, scope, false)
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	op, ok := d.epochOperation(read)
	if !ok {
		t.Fatal("missing pinned epoch")
	}
	raw, err := d.client.Get(ctx, op.view.dataKey("one")).Bytes()
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Generation string `json:"generation"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	v, err := strconv.ParseUint(envelope.Generation, 10, 64)
	if err != nil || v == 0 {
		t.Fatalf("expected facade write receipt: %q %v", envelope.Generation, err)
	}
	// A rolled-back wide integer has the longest sorted-map header. Compare
	// the whole receipt as text: neighboring uint64s round to the same float.
	const maxTicket = ^uint64(0)
	wide, err := json.Marshal(map[string]any{
		"__thinkgo_cache_envelope": "thinkgo-cache-value-v1", "encoding": "integer:json-number-wide",
		"generation": strconv.FormatUint(maxTicket, 10), "value": "18446744073709551616",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.client.Set(ctx, op.view.dataKey("wide"), wide, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	keys, versions, want := make([]string, 67), make([]uint64, 67), make([]bool, 67)
	for i := range keys {
		keys[i], versions[i], want[i] = "one", v, true
	}
	keys[63], want[63] = "missing", false
	keys[64], versions[64] = "wide", maxTicket
	keys[65], versions[65], want[65] = "wide", maxTicket-1, false
	versions[66], want[66] = v+1, false
	if flags, used, err := d.VerifyCacheEpochVersions(read, keys, versions); !used || err != nil || !slices.Equal(flags, want) {
		t.Fatalf("verification across pages: %v %t %v", flags, used, err)
	}
	if flags, used, err := d.VerifyCacheEpochVersions(read, keys, versions[:1]); !used || !errors.Is(err, ErrRedisWritePermissionLost) || flags != nil {
		t.Fatalf("unequal vector sizes yielded partial results: %v %t %v", flags, used, err)
	}
	if err := d.client.Del(ctx, op.view.anchor).Err(); err != nil {
		t.Fatal(err)
	}
	if flags, used, err := d.VerifyCacheEpochVersions(read, keys, versions); !used || !errors.Is(err, ErrRedisWritePermissionLost) || flags != nil {
		t.Fatalf("retired epoch yielded usable receipts: %v %t %v", flags, used, err)
	}
}

func TestEpochRestoredVersionHeaderFormats(t *testing.T) {
	testEpochRestoredVersionHeaderFormats(t, newEpochCoverageStore(t))
}

func testEpochRestoredVersionHeaderFormats(t *testing.T, d *Redis) {
	t.Helper()
	ctx := t.Context()
	read, end, err := d.BeginCacheEpochOperation(ctx, "version-headers", false)
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	op, ok := d.epochOperation(read)
	if !ok {
		t.Fatal("missing pinned epoch")
	}

	const ticket = ^uint64(0)
	cases := []struct {
		name, encoding, next string
		match                bool
	}{
		{"int", "int", "value", true},
		{"int64", "int64", "origin", true},
		{"uint", "uint", "origin", true},
		{"uint64", "uint64", "value", true},
		{"json-number", "json-number", "value", true},
		{"wide-int", "json-number-wide", "origin", true},
		{"unknown-kind", "int128", "value", false},
		{"variant", "uint64-extra", "value", false},
		{"unknown-field", "int64", "revision", false},
		{"similarly-named-field", "int", "values", false},
	}
	for _, row := range cases {
		t.Run(row.name, func(t *testing.T) {
			// json.Marshal sorts the keys, as when restoring a decoded snapshot.
			envelope := map[string]string{
				"__thinkgo_cache_envelope": "thinkgo-cache-value-v1",
				"encoding":                 "integer:" + row.encoding,
				"generation":               strconv.FormatUint(ticket, 10),
				row.next:                   "42",
			}
			if row.next == "origin" {
				envelope["value"] = "42"
			}
			payload, err := json.Marshal(envelope)
			if err != nil {
				t.Fatal(err)
			}
			if err := d.client.Set(ctx, op.view.dataKey(row.name), payload, time.Minute).Err(); err != nil {
				t.Fatal(err)
			}
			if flags, used, err := d.VerifyCacheEpochVersions(read, []string{row.name}, []uint64{ticket}); !used || err != nil || !slices.Equal(flags, []bool{row.match}) {
				t.Fatalf("header verification: %v %t %v; want %t", flags, used, err, row.match)
			}
		})
	}
}
