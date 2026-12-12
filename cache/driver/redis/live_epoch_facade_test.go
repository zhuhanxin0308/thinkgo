//go:build integration

package redis

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/zhuhanxin0308/thinkgo/v3/cache"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/cachekey"
)

func cleanupEpochLivePrefix(tb testing.TB, client *Redis) {
	tb.Helper()
	tb.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		iter := client.client.Scan(ctx, 0, redisScanPattern(redisIsolatedRoot(client.prefix)+"e:"), 256).Iterator()
		var keys []string
		for iter.Next(ctx) {
			keys = append(keys, iter.Val())
		}
		if err := iter.Err(); err != nil {
			tb.Error(err)
		}
		for window := range slices.Chunk(keys, 256) {
			if err := client.client.Del(ctx, window...).Err(); err != nil {
				tb.Error(err)
			}
		}
	})
}

func testLiveRedisEpochTaggedFlush16400(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		name := fmt.Sprintf("epoch=%t", enabled)
		t.Run(name, func(t *testing.T) {
			client := connectLiveRedis(t)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			client.epochProfile = enabled
			cleanupEpochLivePrefix(t, client)
			manager := cache.NewCache(nil, client)
			outer, err := manager.Tag("catalog-A", "catalog-B")
			if err != nil {
				t.Fatal(err)
			}
			scope := cacheFenceMetadataPrefix + "default:sequence"
			var operation context.Context = ctx
			var permit *redisEpochWritePermission
			if enabled {
				pinned, done, err := client.beginEpochOperation(ctx, scope, true)
				if err != nil {
					t.Fatal(err)
				}
				defer done()
				operation = pinned
				op, ok := client.epochOperation(operation)
				if !ok {
					t.Fatal("empty experiment")
				}
				permit = op.permission
			}
			gen, err := client.IncContext(operation, scope, 1)
			if err != nil {
				t.Fatal(err)
			}
			type item struct {
				key   string
				value any
			}
			items := make([]item, 0, 32802)
			for _, tag := range []string{"catalog-A", "catalog-B"} {
				members := make([]string, 8200)
				for i := range members {
					key := fmt.Sprintf("%s:%d", tag, i)
					members[i] = key
					reverse := sha256.Sum256([]byte(key))
					items = append(items, item{cachekey.TagReverseMetadataPrefix + "default:" + hex.EncodeToString(reverse[:]), []string{tag}})
					items = append(items, item{key, map[string]any{
						"__thinkgo_cache_envelope": "thinkgo-cache-value-v1", "generation": fmt.Sprint(gen), "value": "cached",
					}})
				}
				items = append(items, item{cachekey.TagMetadataPrefix + "default:" + tag, members})
			}
			for window := range slices.Chunk(items, 128) {
				_, err := client.client.Pipelined(operation, func(pipe redis.Pipeliner) error {
					for _, item := range window {
						raw, err := json.Marshal(item.value)
						if err != nil {
							return err
						}
						if permit != nil {
							queueEpochValue(operation, pipe, *permit, item.key, raw, false, false, 5*time.Minute, nil)
						} else {
							pipe.Set(operation, client.withPrefix(item.key), raw, 5*time.Minute)
						}
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			if v, found, err := manager.Get("catalog-B:8199"); err != nil || !found || v != "cached" {
				t.Fatal(v, found, err)
			}
			started := time.Now()
			err = outer.FlushContext(ctx)
			t.Logf("Tagged.Flush for 16,400 live indexed keys: %s; error=%v", time.Since(started), err)
			if !enabled {
				if !errors.Is(err, cache.ErrCacheInvalidationCapacity) {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"catalog-A:0", "catalog-A:8199", "catalog-B:0", "catalog-B:8199"} {
				if _, found, err := manager.Get(key); err != nil || found {
					t.Fatal(key, found, err)
				}
			}
			if permit == nil {
				t.Fatal("missing epoch receipt")
			}
			if amount, err := client.client.HLen(ctx, permit.view.anchor).Result(); err != nil || amount < 16400 {
				t.Fatalf("missing exact invalidation receipts: %d %v", amount, err)
			}
		})
	}
}

func BenchmarkLiveRedisEpochFacade(b *testing.B) {
	for _, size := range []int{64, 64 << 10} {
		for _, epoch := range []bool{false, true} {
			for _, kind := range []string{"Get", "GetMany-16", "Update"} {
				b.Run(fmt.Sprintf("%s/%d/epoch=%t", kind, size, epoch), func(b *testing.B) {
					client := connectLiveRedis(b)
					client.epochProfile = epoch
					cleanupEpochLivePrefix(b, client)
					manager := cache.NewCache(nil, client)
					value := strings.Repeat("x", size)
					keys := make([]string, 16)
					for i := range keys {
						keys[i] = fmt.Sprintf("item:%d", i)
						if err := manager.Set(keys[i], value, time.Hour); err != nil {
							b.Fatal(err)
						}
					}
					update := func(v any, found bool) (any, bool, error) {
						if !found {
							return nil, false, errors.New("missing seeded value")
						}
						return v, false, nil
					}
					b.ReportAllocs()
					for b.Loop() {
						switch kind {
						case "Get":
							if _, found, err := manager.Get(keys[0]); err != nil || !found {
								b.Fatal(found, err)
							}
						case "GetMany-16":
							if v, err := manager.GetMany(keys); err != nil || len(v) != 16 {
								b.Fatal(len(v), err)
							}
						case "Update":
							if err := manager.Update(keys[0], time.Hour, update); err != nil {
								b.Fatal(err)
							}
						}
					}
				})
			}
		}
	}
}

func testLiveRedisIsolatedV2PublicOperations(t *testing.T) {
	driver := connectLiveRedis(t, "isolated-v2")
	cleanupEpochLivePrefix(t, driver)
	if err := driver.Set("raw", "value", 0); !errors.Is(err, ErrRedisEpochFacadeRequired) {
		t.Fatal(err)
	}
	if _, _, err := driver.Get("raw"); !errors.Is(err, ErrRedisEpochFacadeRequired) {
		t.Fatal(err)
	}
	if err := driver.Clear(); !errors.Is(err, ErrRedisEpochFacadeRequired) {
		t.Fatal(err)
	}
	c := cache.NewCache(nil, driver)
	scope := cacheFenceMetadataPrefix + "default:sequence"
	if err := c.Set("counter", int64(4), time.Minute); err != nil {
		t.Fatal(err)
	}
	if n, err := c.Inc("counter", 4); err != nil || n != 8 {
		t.Fatal(n, err)
	}
	if n, err := c.Dec("counter", 1); err != nil || n != 7 {
		t.Fatal(n, err)
	}
	if _, err := c.Remember("memo", time.Minute, func() (any, error) { return "ordinary", nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := c.RememberWithLock("locked", time.Minute, 30*time.Second, func() (any, error) { return "guarded", nil }); err != nil {
		t.Fatal(err)
	}
	if err := c.SetMany(map[string]any{"a": "prior", "z": "present"}, time.Minute); err != nil {
		t.Fatal(err)
	}
	cached, err := c.GetMany([]string{"counter", "memo", "locked", "a", "z"})
	if err != nil || len(cached) != 5 || cached["counter"] != int64(7) {
		t.Fatal(cached, err)
	}
	held, err := c.Lock("handoff", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if yes, err := held.Acquire(); err != nil || !yes {
		t.Fatal(yes, err)
	}
	old, err := driver.pinStoreEpoch(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := driver.client.Del(t.Context(), old.anchor).Err(); err != nil {
		t.Fatal(err)
	}
	next, err := c.Lock("handoff", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if yes, err := next.Acquire(); err != nil || !yes {
		t.Fatal(yes, err)
	}
	if yes, err := held.Release(); err != nil || yes {
		t.Fatalf("old lock touched successor: %t %v", yes, err)
	}
	if yes, err := next.Renew(time.Minute); err != nil || !yes {
		t.Fatal(yes, err)
	}
	if yes, err := next.Release(); err != nil || !yes {
		t.Fatal(yes, err)
	}
	active, err := driver.pinStoreEpoch(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := driver.epochCleanupStep(t.Context(), active, &epochMaintenanceState{id: active.id}); err != nil {
		t.Fatal(err)
	}
	if n, err := driver.client.Exists(t.Context(), old.dataKey("memo")).Result(); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if n, err := driver.client.Exists(t.Context(), active.anchor).Result(); err != nil || n != 1 {
		t.Fatal(n, err)
	}
}

func testLiveRedisEpochFacadeExpiredUpdateAndRollback(t *testing.T) {
	d := connectLiveRedis(t, "isolated-v2")
	cleanupEpochLivePrefix(t, d)
	c := cache.NewCache(nil, d)
	if err := c.Set("a", "prior", time.Minute); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	view, err := d.pinStoreEpoch(ctx, cacheFenceMetadataPrefix+"default:sequence")
	if err != nil {
		t.Fatal(err)
	}
	short := func() context.Context {
		p, err := d.issueEpochWritePermission(ctx, view, 300*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		return context.WithValue(ctx, redisEpochContextKey{}, &redisEpochOperation{backend: d, view: view, permission: &p})
	}
	err = c.UpdateContext(short(), "a", time.Minute, func(value any, found bool) (any, bool, error) {
		if value != "prior" || !found {
			t.Fatalf("snapshot: %v %t", value, found)
		}
		time.Sleep(350 * time.Millisecond)
		return "late", false, nil
	})
	if !errors.Is(err, cache.ErrCacheLockLost) {
		t.Fatal(err)
	}
	if v, found, err := c.Get("a"); err != nil || !found || v != "prior" {
		t.Fatal(v, found, err)
	}
	encodeErr := errors.New("synthetic serialization failure")
	err = c.SetManyContext(short(), map[string]any{
		"a": "committed before expiry",
		"z": afterMarshalingPause(func() ([]byte, error) {
			time.Sleep(350 * time.Millisecond)
			return nil, encodeErr
		}),
	}, time.Minute)
	if !errors.Is(err, cache.ErrCacheLockLost) || !errors.Is(err, encodeErr) {
		t.Fatal(err)
	}
	if v, found, err := c.Get("a"); err != nil || !found || v != "committed before expiry" {
		t.Fatal(v, found, err)
	}
	if _, found, err := c.Get("z"); err != nil || found {
		t.Fatal(found, err)
	}
}

type pausedEpochRead struct {
	*Redis
	bulk            bool
	once            sync.Once
	sampled, resume chan struct{}
}

func (p *pausedEpochRead) wait() {
	p.once.Do(func() { close(p.sampled); <-p.resume })
}
func (p *pausedEpochRead) GetContext(ctx context.Context, key string) (any, bool, error) {
	value, found, err := p.Redis.GetContext(ctx, key)
	if !p.bulk && key == "target" && found && err == nil {
		p.wait()
	}
	return value, found, err
}
func (p *pausedEpochRead) GetManyContext(ctx context.Context, keys []string) (map[string]any, error) {
	values, err := p.Redis.GetManyContext(ctx, keys)
	if _, found := values["target"]; p.bulk && found && err == nil {
		p.wait()
	}
	return values, err
}

func testLiveRedisEpochReadDuringWatermarkRetirement(t *testing.T) {
	for _, bulk := range []bool{false, true} {
		t.Run(fmt.Sprint(bulk), func(t *testing.T) {
			client := connectLiveRedis(t, "isolated-v2")
			client.epochJanitor = false
			cleanupEpochLivePrefix(t, client)
			writer := cache.NewCache(nil, client)
			if err := writer.Set("target", "old already invalidated", time.Minute); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			view, err := client.pinStoreEpoch(ctx, cacheFenceMetadataPrefix+"default:sequence")
			if err != nil {
				t.Fatal(err)
			}
			publish, done, err := client.beginEpochOperation(ctx, cacheFenceMetadataPrefix+"default:sequence", true)
			if err != nil {
				t.Fatal(err)
			}
			fence, err := client.IncContext(publish, cacheFenceMetadataPrefix+"default:sequence", 1)
			if err != nil {
				done()
				t.Fatal(err)
			}
			// Pause after logical invalidation but before physical cleanup, as
			// can occur during normal incremental deletion.
			_, err = client.PublishEpochKeyInvalidation(publish, []string{"target"}, uint64(fence), "", "")
			done()
			if err != nil {
				t.Fatal(err)
			}
			resume := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(resume) })
			defer unblock()
			hold := &pausedEpochRead{Redis: client, bulk: bulk, sampled: make(chan struct{}), resume: resume}
			reader := cache.NewCache(nil, hold)
			answer := make(chan error, 1)
			go func() {
				if bulk {
					items, err := reader.GetMany([]string{"target", "untouched"})
					if _, found := items["target"]; found {
						err = fmt.Errorf("returned invalidated batch value %v", items["target"])
					}
					answer <- err
				} else {
					value, found, err := reader.Get("target")
					if found {
						err = fmt.Errorf("returned invalidated value %v", value)
					}
					answer <- err
				}
			}()
			select {
			case <-hold.sampled:
			case err := <-answer:
				t.Fatalf("did not read old storage before retirement: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("fixture wait deadline")
			}
			erase, closed, err := client.beginEpochOperation(ctx, cacheFenceMetadataPrefix+"default:sequence", true)
			if err != nil {
				t.Fatal(err)
			}
			err = client.DeleteContext(erase, "target")
			closed()
			if err != nil {
				t.Fatal(err)
			}
			if err := drainEpochExactMaintenance(ctx, client, view); err != nil {
				t.Fatal(err)
			}
			if exists, err := client.client.HExists(ctx, view.anchor, "exact:target").Result(); err != nil || exists {
				t.Fatal(exists, err)
			}
			unblock()
			if err := <-answer; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func testLiveRedisEpochRMWCannotCrossWatermarkRevision(t *testing.T) {
	client := connectLiveRedis(t, "isolated-v2")
	client.epochJanitor = false
	cleanupEpochLivePrefix(t, client)
	writer := cache.NewCache(nil, client)
	if err := writer.Set("target", "original raw value", time.Minute); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	scope := cacheFenceMetadataPrefix + "default:sequence"
	view, err := client.pinStoreEpoch(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	original, err := client.client.Get(ctx, view.dataKey("target")).Result()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	err = writer.Update("target", time.Minute, func(v any, found bool) (any, bool, error) {
		n++
		if v != "original raw value" || !found {
			t.Fatalf("incorrect original snapshot: %v %t", v, found)
		}
		publish, done, err := client.beginEpochOperation(ctx, scope, true)
		if err != nil {
			return nil, false, err
		}
		defer done()
		fence, err := client.IncContext(publish, scope, 1)
		if err != nil {
			return nil, false, err
		}
		_, err = client.PublishEpochKeyInvalidation(publish, []string{"target"}, uint64(fence), "", "")
		return "must not commit", false, err
	})
	if !errors.Is(err, cache.ErrCacheLockLost) || n != 1 {
		t.Fatalf("unexpected result %v (%d callbacks)", err, n)
	}
	if current, err := client.client.Get(ctx, view.dataKey("target")).Result(); err != nil || current != original {
		t.Fatalf("invalidated write changed physical record: %s, %v", current, err)
	}
}

func testLiveRedisEpochExpiredTagGuardDoesNotSetValue(t *testing.T) {
	d := connectLiveRedis(t, "isolated-v2")
	cleanupEpochLivePrefix(t, d)
	c := cache.NewCache(nil, d)
	if err := c.Set("target", "committed value", time.Minute); err != nil {
		t.Fatal(err)
	}
	tag, err := c.Tag("catalog")
	if err != nil {
		t.Fatal(err)
	}
	scope := cacheFenceMetadataPrefix + "default:sequence"
	view, err := d.pinStoreEpoch(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	policyLock := view.lockKey(managerLockKeyPrefix + "tag:default")
	err = tag.Set("target", afterMarshalingPause(func() ([]byte, error) {
		// The long-lived store permission still exists. Expire only the
		// particular index lock, as in a paused renewal.
		if ok, err := d.client.PExpire(t.Context(), policyLock, time.Millisecond).Result(); err != nil || !ok {
			return nil, fmt.Errorf("tag fixture lock unavailable: %t %v", ok, err)
		}
		time.Sleep(10 * time.Millisecond)
		return []byte(`"stale tag writer"`), nil
	}), time.Minute)
	if !errors.Is(err, cache.ErrCacheLockLost) {
		t.Fatal(err)
	}
	if value, found, err := c.Get("target"); err != nil || !found || value != "committed value" {
		t.Fatal(value, found, err)
	}
}

func testLiveRedisEpochRenewalCauseAcrossFacade(t *testing.T) {
	d := connectLiveRedis(t, "isolated-v2")
	cleanupEpochLivePrefix(t, d)
	d.epochRenewInterval = time.Millisecond
	c := cache.NewCache(nil, d)
	if err := c.Set("prior", "before", time.Minute); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	scope := cacheFenceMetadataPrefix + "default:sequence"
	open := func(parent context.Context) (context.Context, func(), *redisEpochOperation) {
		t.Helper()
		pinned, done, err := d.beginEpochOperation(parent, scope, true)
		if err != nil {
			t.Fatal(err)
		}
		op, ok := d.epochOperation(pinned)
		if !ok || op.permission == nil {
			t.Fatal("missing protected operation")
		}
		return pinned, done, op
	}
	lose := func(scoped context.Context, op *redisEpochOperation) {
		t.Helper()
		// Only this fixture's renewable receipt disappears. The Redis
		// renewal command, rather than a client-side synthetic error,
		// discovers the loss.
		if err := d.client.Del(ctx, op.permission.ticket).Err(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-scoped.Done():
			if !errors.Is(context.Cause(scoped), cache.ErrCacheLockLost) {
				t.Fatal(context.Cause(scoped))
			}
		case <-time.After(3 * time.Second):
			t.Fatal("real renewal did not observe the missing receipt")
		}
	}
	runUpdate, done, op := open(ctx)
	err := c.UpdateContext(runUpdate, "prior", time.Minute, func(value any, found bool) (any, bool, error) {
		if value != "before" || !found {
			t.Fatalf("unexpected prior value %v %t", value, found)
		}
		lose(runUpdate, op)
		return "discarded", false, nil
	})
	done()
	if !errors.Is(err, cache.ErrCacheLockLost) {
		t.Fatalf("Update lost underlying lease cause: %v", err)
	}
	if value, found, err := c.Get("prior"); err != nil || !found || value != "before" {
		t.Fatal(value, found, err)
	}

	runLoad, finish, op := open(ctx)
	_, err = c.RememberContext(runLoad, "uncached", time.Minute, func() (any, error) {
		lose(runLoad, op)
		return "must not store", nil
	})
	finish()
	if !errors.Is(err, cache.ErrCacheLockLost) {
		t.Fatalf("Remember lost underlying lease cause: %v", err)
	}
	if _, found, err := c.Get("uncached"); err != nil || found {
		t.Fatal(found, err)
	}

	runLoadAgain, finishAgain, op := open(ctx)
	loaderErr := errors.New("business loader error")
	_, err = c.RememberContext(runLoadAgain, "uncached", time.Minute, func() (any, error) {
		lose(runLoadAgain, op)
		return nil, loaderErr
	})
	finishAgain()
	if err != loaderErr {
		t.Fatalf("lease cancellation masked real loader result: %v", err)
	}

	userContext, cancel := context.WithCancel(ctx)
	canceled, stop, _ := open(userContext)
	err = c.UpdateContext(canceled, "prior", time.Minute, func(any, bool) (any, bool, error) {
		cancel()
		return "cancelled", false, nil
	})
	stop()
	if !errors.Is(err, context.Canceled) || errors.Is(err, cache.ErrCacheLockLost) {
		t.Fatalf("caller cancel changed into lease loss: %v", err)
	}
	if value, found, err := c.Get("prior"); err != nil || !found || value != "before" {
		t.Fatal(value, found, err)
	}
}

type epochInFlightHook struct {
	match   func(redis.Cmder) bool
	waitAt  int64
	count   atomic.Int64
	waiting chan struct{}
}

func (h *epochInFlightHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *epochInFlightHook) wait(ctx context.Context) error {
	close(h.waiting)
	<-ctx.Done()
	return ctx.Err()
}
func (h *epochInFlightHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if h.match(cmd) && h.count.Add(1) == h.waitAt {
			return h.wait(ctx)
		}
		return err
	}
}
func (h *epochInFlightHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		err := next(ctx, cmds)
		for _, cmd := range cmds {
			if h.match(cmd) && h.count.Add(1) == h.waitAt {
				return h.wait(ctx)
			}
		}
		return err
	}
}
func testLiveRedisEpochInFlightCancellationCause(t *testing.T) {
	for _, tc := range []struct {
		name, match string
		at          int64
		run         func(context.Context, *cache.Cache) error
	}{
		{"tag-metadata-preflight", cachekey.TagReverseMetadataPrefix, 1, func(ctx context.Context, c *cache.Cache) error { return c.SetContext(ctx, "prior", "new") }},
		{"atomic-invalidation-guard", `return redis.call("HGET",KEYS[1],"invalidation-revision")`, 1, func(ctx context.Context, c *cache.Cache) error {
			return c.UpdateContext(ctx, "prior", time.Minute, func(any, bool) (any, bool, error) { return "new", false, nil })
		}},
		{"batch-exact-preflight", `result[i-1]=redis.call("HGET",KEYS[1],"exact:"`, 1, func(ctx context.Context, c *cache.Cache) error {
			return c.SetManyContext(ctx, map[string]any{"prior": "new", "second": "new"})
		}},
		{"batch-prefix-preflight", "default:prefixes", 1, func(ctx context.Context, c *cache.Cache) error {
			return c.SetManyContext(ctx, map[string]any{"prior": "new", "second": "new"})
		}},
		{"remember-authoritative-reread", ":data:", 2, func(ctx context.Context, c *cache.Cache) error {
			_, err := c.RememberContext(ctx, "memo", time.Minute, func() (any, error) { return "new", nil })
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := connectLiveRedis(t, "isolated-v2")
			d.epochJanitor = false
			d.epochRenewInterval = time.Millisecond
			cleanupEpochLivePrefix(t, d)
			c := cache.NewCache(nil, d)
			if err := c.Set("prior", "existing", time.Minute); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			pinned, done, err := d.beginEpochOperation(ctx, cacheFenceMetadataPrefix+"default:sequence", true)
			if err != nil {
				t.Fatal(err)
			}
			defer done()
			matched := func(cmd redis.Cmder) bool {
				if cmd.Name() != "eval" {
					return false
				}
				for _, a := range cmd.Args() {
					v, ok := a.(string)
					if ok && strings.Contains(v, tc.match) {
						if tc.name == "remember-authoritative-reread" && !strings.HasSuffix(v, ":memo") {
							continue
						}
						return true
					}
				}
				return false
			}
			hook := &epochInFlightHook{match: matched, waitAt: tc.at, waiting: make(chan struct{})}
			d.client.AddHook(hook)
			answer := make(chan error, 1)
			go func() { answer <- tc.run(pinned, c) }()
			select {
			case <-hook.waiting:
			case err := <-answer:
				t.Fatalf("never reached the armed Redis reply: %v", err)
			case <-ctx.Done():
				t.Fatal("in-flight fixture timed out")
			}
			op, ok := d.epochOperation(pinned)
			if !ok {
				t.Fatal("operation lost its context")
			}
			if err := d.client.Del(ctx, op.permission.ticket).Err(); err != nil {
				t.Fatal(err)
			}
			if err := <-answer; !errors.Is(err, cache.ErrCacheLockLost) {
				t.Fatalf("ordinary command completion lost the cause: %v", err)
			}
			if v, found, err := c.Get("prior"); err != nil || !found || v != "existing" {
				t.Fatal(v, found, err)
			}
			if _, found, err := c.Get("memo"); err != nil || found {
				t.Fatal(found, err)
			}
		})
	}
}

func testLiveRedisEpochSustainedAdmissionBudget(t *testing.T) {
	d := connectLiveRedis(t, "isolated-v2")
	d.epochJanitor = false
	cleanupEpochLivePrefix(t, d)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	c := cache.NewCache(nil, d)
	tag, err := c.Tag("catalog")
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"keep", "other"} {
		if err := tag.Set(key, "committed", time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	scope := cacheFenceMetadataPrefix + "default:sequence"
	view, err := d.pinStoreEpoch(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	old, err := d.issueEpochWritePermission(ctx, view, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	publish, finish, err := d.beginEpochOperation(ctx, scope, true)
	if err != nil {
		t.Fatal(err)
	}
	fence, err := d.IncContext(publish, scope, 1)
	if err != nil {
		finish()
		t.Fatal(err)
	}
	// A count under the hard limit can still exhaust the byte budget.
	var large []string
	for i := 0; i < 8300; i++ {
		large = append(large, fmt.Sprint(i)+":"+strings.Repeat("x", 4100))
	}
	if _, err := d.PublishEpochKeyInvalidation(publish, large, uint64(fence), "", ""); !errors.Is(err, cache.ErrCacheInvalidationCapacity) {
		finish()
		t.Fatalf("byte-cap admission: %v", err)
	}
	if got, err := d.client.HGet(ctx, view.anchor, "exact-bytes").Int64(); err != nil || got != 0 {
		finish()
		t.Fatalf("byte-cap failure published metadata: %d %v", got, err)
	}
	keys := make([]string, maxEpochExactRecords-1)
	for i := range keys {
		keys[i] = fmt.Sprintf("far-%d", i)
	}
	for window := range slices.Chunk(keys, 1024) {
		if _, err := d.PublishEpochKeyInvalidation(publish, window, uint64(fence), "", ""); err != nil {
			finish()
			t.Fatal(err)
		}
	}
	finish()
	if err := tag.FlushContext(ctx); !errors.Is(err, cache.ErrCacheInvalidationCapacity) {
		t.Fatalf("capacity failure should reject both tagged keys: %v", err)
	}
	for _, key := range []string{"keep", "other"} {
		if exact, err := d.client.HExists(ctx, view.anchor, "exact:"+key).Result(); err != nil || exact {
			t.Fatal(key, exact, err)
		}
		if v, found, err := c.GetContext(ctx, key); err != nil || !found || v != "committed" {
			t.Fatal(key, v, found, err)
		}
	}
	if err := c.ForgetContext(ctx, "keep"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 128; i++ {
		if err := c.ForgetContext(ctx, "other"); !errors.Is(err, cache.ErrCacheInvalidationCapacity) {
			t.Fatalf("repeat %d did not enforce stable bucket quota: %v", i, err)
		}
	}
	if n, err := d.client.HGet(ctx, view.anchor, "exact-count").Int64(); err != nil || n != maxEpochExactRecords {
		t.Fatalf("unexpected retained count: %d %v", n, err)
	}
	if err := drainEpochExactMaintenance(ctx, d, view); err != nil {
		t.Fatal(err)
	}
	if n, err := d.client.HGet(ctx, view.anchor, "exact-count").Int64(); err != nil || n != maxEpochExactRecords {
		t.Fatalf("active older receipt could no longer protect old exact history: %d %v", n, err)
	}
	if ok, err := d.client.PExpire(ctx, old.ticket, time.Millisecond).Result(); err != nil || !ok {
		t.Fatal(ok, err)
	}
	time.Sleep(10 * time.Millisecond)
	if err := drainEpochExactMaintenance(ctx, d, view); err != nil {
		t.Fatal(err)
	}
	if n, err := d.client.HGet(ctx, view.anchor, "exact-count").Int64(); err != nil || n != 0 {
		t.Fatalf("expired older receipt did not allow reclamation: %d %v", n, err)
	}
	if n, err := d.client.HGet(ctx, view.anchor, "exact-bytes").Int64(); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if v, found, err := c.GetContext(ctx, "other"); err != nil || !found || v != "committed" {
		t.Fatal(v, found, err)
	}
	if err := c.ForgetContext(ctx, "other"); err != nil {
		t.Fatalf("valid admission did not resume: %v", err)
	}
}

func testLiveRedisEpochPermissionAdmissionBudget(t *testing.T) {
	d := connectLiveRedis(t, "isolated-v2")
	d.epochJanitor = false
	cleanupEpochLivePrefix(t, d)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	c := cache.NewCache(nil, d)
	if err := c.Set("keep", "committed", time.Hour); err != nil {
		t.Fatal(err)
	}
	view, err := d.pinStoreEpoch(ctx, cacheFenceMetadataPrefix+"default:sequence")
	if err != nil {
		t.Fatal(err)
	}
	tickets := make([]string, maxEpochPermissionReceipts)
	for i := range tickets {
		tickets[i] = view.anchor + ":ticket:" + view.id + ":" + newRedisEpochID()
	}
	for window := range slices.Chunk(tickets, 128) {
		commands := make([]*redis.Cmd, 0, len(window))
		if _, err := d.client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for _, key := range window {
				commands = append(commands, pipe.Eval(ctx, redisIssueEpochPermissionScript, []string{view.anchor, key}, view.id, 1000, maxEpochPermissionReceipts))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, cmd := range commands {
			if err := redisEpochPermissionResult(cmd); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := c.SetContext(ctx, "keep", "must not write"); !errors.Is(err, cache.ErrCacheWritePermissionCapacity) {
		t.Fatal(err)
	}
	if v, found, err := c.GetContext(ctx, "keep"); err != nil || !found || v != "committed" {
		t.Fatal(v, found, err)
	}
	for window := range slices.Chunk(tickets, 128) {
		if _, err := d.client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for _, key := range window {
				pipe.PExpire(ctx, key, time.Millisecond)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(10 * time.Millisecond)
	if err := drainEpochExactMaintenance(ctx, d, view); err != nil {
		t.Fatal(err)
	}
	if n, err := d.client.HGet(ctx, view.anchor, "permit-count").Int64(); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if err := c.SetContext(ctx, "keep", "available"); err != nil {
		t.Fatal(err)
	}
}
