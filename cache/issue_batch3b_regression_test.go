package cache

import (
	"errors"
	"fmt"
	cacheDriver "github.com/zhuhanxin0308/thinkgo/v3/cache/driver"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestIssue602TaggedFlushPreservesLiveValueOnForwardGhost 验证 TaggedCache.Flush 在反向证明缺失时绝不推进存活业务键的失效水位。
func TestIssue602TaggedFlushPreservesLiveValueOnForwardGhost(t *testing.T) {
	for name, factory := range batchRollbackBackends() {
		t.Run(name, func(t *testing.T) {
			raw := factory(t)
			ghostCache := NewCache(nil, raw)

			if err := ghostCache.Set("live_key", "important_data", 0); err != nil {
				t.Fatal(err)
			}
			gt1, err := ghostCache.Tag("t1")
			if err != nil {
				t.Fatal(err)
			}
			if err := gt1.Set("tagged_victim", "delete_me", 0); err != nil {
				t.Fatal(err)
			}
			// 注入孤立正向成员：包含存活无标签键 "live_key"、真实标签键 "tagged_victim" 与已不存在的幽灵键 "dead_ghost"
			if err := raw.Set(ghostCache.tagMetaKey("t1"), []string{"live_key", "tagged_victim", "dead_ghost"}, 0); err != nil {
				t.Fatal(err)
			}

			if err := gt1.Flush(); err != nil {
				t.Fatalf("TaggedCache.Flush failed: %v", err)
			}

			val, found, err := ghostCache.Get("live_key")
			if err != nil || !found || val != "important_data" {
				t.Fatalf("forwardGhost killed live business key! found=%t val=%#v err=%v", found, val, err)
			}
			if _, found, err := ghostCache.Get("tagged_victim"); err != nil || found {
				t.Fatalf("valid tagged key was not flushed: found=%t err=%v", found, err)
			}
			if _, metaFound, err := raw.Get(ghostCache.tagMetaKey("t1")); err != nil || metaFound {
				t.Fatalf("orphan forward tag metadata was not cleaned: found=%t err=%v", metaFound, err)
			}
		})
	}
}

// TestIssue602TagFlushTwoLargeTagsAndLongRunningForgetPruneCompletedScopes 验证两个 8200 键合法标签联合清理与单桶长期 Forget 均不溢出。
func TestIssue602TagFlushTwoLargeTagsAndLongRunningForgetPruneCompletedScopes(t *testing.T) {
	// 1. 两个各含 8,200 键的合法标签（共 16,400 > 旧上限 16,384）联合 Flush 100% 成功
	memCap := cacheDriver.NewMemory()
	capCache := NewCache(nil, memCap)
	// 直接使用批量标签绑定与写入加速构建 2 × 8,200 个真实标签键（与 TaggedCache.Set 元数据结构 100% 一致）
	const membersPerTag = 8200
	membersA := make([]string, 0, membersPerTag)
	membersB := make([]string, 0, membersPerTag)
	for i := 0; i < membersPerTag; i++ {
		ka := fmt.Sprintf("a_key_%d", i)
		kb := fmt.Sprintf("b_key_%d", i)
		membersA = append(membersA, ka)
		membersB = append(membersB, kb)
		if err := capCache.Set(ka, i, time.Hour); err != nil {
			t.Fatal(err)
		}
		if err := memCap.Set(capCache.tagReverseKey(ka), []string{"tagA"}, 0); err != nil {
			t.Fatal(err)
		}
		if err := capCache.Set(kb, i, time.Hour); err != nil {
			t.Fatal(err)
		}
		if err := memCap.Set(capCache.tagReverseKey(kb), []string{"tagB"}, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := memCap.Set(capCache.tagMetaKey("tagA"), membersA, 0); err != nil {
		t.Fatal(err)
	}
	if err := memCap.Set(capCache.tagMetaKey("tagB"), membersB, 0); err != nil {
		t.Fatal(err)
	}

	tcBoth, err := capCache.Tag("tagA", "tagB")
	if err != nil {
		t.Fatal(err)
	}
	if err := tcBoth.Flush(); err != nil {
		t.Fatalf("joint Flush of 16,400 legal tagged keys overflowed: %v", err)
	}
	for _, sample := range []string{"a_key_0", "a_key_8199", "b_key_0", "b_key_8199"} {
		if _, found, err := capCache.Get(sample); err != nil || found {
			t.Fatalf("sample key %s survived joint Flush: found=%t err=%v", sample, found, err)
		}
	}

	// 2. 单桶长期累计 Forget 超过 maxCacheInvalidationScopes 后自动裁剪已完成旧水位
	memLong := cacheDriver.NewMemory()
	longCache := NewCache(nil, memLong)
	const targetBucket = 0
	const totalSameBucketKeys = maxCacheInvalidationScopes + 300
	collected := 0
	for seq := 0; collected < totalSameBucketKeys; seq++ {
		candidate := fmt.Sprintf("ephemeral_%d", seq)
		if keyInvalidationBucket(candidate) != targetBucket {
			continue
		}
		collected++
		if err := longCache.Set(candidate, seq, time.Minute); err != nil {
			t.Fatalf("Set(%s) at #%d failed: %v", candidate, collected, err)
		}
		if err := longCache.Forget(candidate); err != nil {
			t.Fatalf("long-running Forget(%s) at #%d leaked bucket capacity: %v", candidate, collected, err)
		}
		if _, found, err := longCache.Get(candidate); err != nil || found {
			t.Fatalf("forgotten key %s remained visible: found=%t err=%v", candidate, found, err)
		}
	}
	rawBucket, bucketFound, err := memLong.Get(longCache.keyInvalidationBucketKey(targetBucket))
	if err != nil || !bucketFound {
		t.Fatalf("expected bucket %d metadata, found=%t err=%v", targetBucket, bucketFound, err)
	}
	if entries, ok := rawBucket.(map[string]interface{}); !ok || len(entries) > maxCacheInvalidationScopes {
		t.Fatalf("bucket %d exceeded maxCacheInvalidationScopes: len=%d", targetBucket, len(entries))
	}
}

// TestIssue602SetManyRollbackNeverResurrectsInvalidatedValues 验证 SetMany 回滚绝不会把已被失效水位屏蔽的旧值赋新代际写活。
func TestIssue602SetManyRollbackNeverResurrectsInvalidatedValues(t *testing.T) {
	for name, factory := range batchRollbackBackends() {
		t.Run(name, func(t *testing.T) {
			raw := factory(t)
			faultErr := errors.New("simulated batch write fault")
			faultDriver := &batchRollbackFaultDriver{Driver: raw, failure: faultErr}
			fastCache := NewCache(nil, raw)
			rollCache := NewCache(nil, faultDriver)

			// 场景 1：Forget("a") 推进精确失效水位后，底层残留未信封旧值 (origin=0)
			if err := fastCache.Forget("a"); err != nil {
				t.Fatal(err)
			}
			if err := raw.Set("a", "dead_legacy", time.Hour); err != nil {
				t.Fatal(err)
			}
			if _, found, err := fastCache.Get("a"); err != nil || found {
				t.Fatalf("precondition failed: dead_legacy should be masked before SetMany, got found=%t err=%v", found, err)
			}

			// 场景 2：已被 ClearPrefix("stale:") 屏蔽的旧代际信封值
			if err := fastCache.Set("stale:item", "dead_enveloped", time.Hour); err != nil {
				t.Fatal(err)
			}
			staleRaw, _, _ := raw.Get("stale:item")
			if err := fastCache.ClearPrefix("stale:"); err != nil {
				t.Fatal(err)
			}
			// 重新注入旧代际信封物理残留
			if err := raw.Set("stale:item", staleRaw, time.Hour); err != nil {
				t.Fatal(err)
			}
			if _, found, err := fastCache.Get("stale:item"); err != nil || found {
				t.Fatalf("precondition failed: stale:item should be masked before SetMany, got found=%t err=%v", found, err)
			}

			// 场景 3：正常存活键 "healthy" 在回滚后仍应恢复原值，而并发在批次中途被 Forget 的键 "mid_forget" 也不得复活
			if err := fastCache.Set("healthy", "alive_before", time.Hour); err != nil {
				t.Fatal(err)
			}
			if err := fastCache.Set("mid_forget", "forgotten_during_batch", time.Hour); err != nil {
				t.Fatal(err)
			}
			faultDriver.beforeReply = func() {
				if err := fastCache.Forget("mid_forget"); err != nil {
					t.Errorf("concurrent Forget failed: %v", err)
				}
			}

			err := rollCache.SetMany(map[string]interface{}{
				"a":          "new_a",
				"healthy":    "new_healthy",
				"mid_forget": "new_mid",
				"stale:item": "new_stale",
				"z-fail":     "trigger",
			}, time.Hour)
			if !errors.Is(err, faultErr) {
				t.Fatalf("expected faultErr, got %v", err)
			}

			for _, deadKey := range []string{"a", "stale:item", "mid_forget"} {
				if val, found, getErr := fastCache.Get(deadKey); getErr != nil || found {
					t.Fatalf("SetMany rollback resurrected invalidated key %q! val=%#v found=%t err=%v", deadKey, val, found, getErr)
				}
			}
			if val, found, getErr := fastCache.Get("healthy"); getErr != nil || !found || val != "alive_before" {
				t.Fatalf("SetMany rollback failed to restore healthy key: val=%#v found=%t err=%v", val, found, getErr)
			}
		})
	}

	// 同时验证 Issue #602 最小复现中的 make(chan int) 序列化错误在 Memory 驱动下同样不复活死数据
	memRoll := cacheDriver.NewMemory()
	rollCache := NewCache(nil, memRoll)
	if err := rollCache.Forget("a"); err != nil {
		t.Fatal(err)
	}
	if err := memRoll.Set("a", "dead_legacy", time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := rollCache.SetMany(map[string]interface{}{"a": "new", "b": make(chan int)}, time.Hour); err == nil {
		t.Fatal("expected SetMany with chan to fail when persisted or validated")
	}
	if val, found, err := rollCache.Get("a"); err != nil || found {
		t.Fatalf("SetMany with chan resurrected dead_legacy: val=%#v found=%t err=%v", val, found, err)
	}
}

type pausedSequenceAndUpdateDriver struct {
	*cacheDriver.Memory
	pauseOnSeq  bool
	targetKey   string
	pauseOnUpd  bool
	started     chan struct{}
	release     chan struct{}
	once        sync.Once
	onceRelease sync.Once
}

func (d *pausedSequenceAndUpdateDriver) Inc(key string, step int64) (int64, error) {
	val, err := d.Memory.Inc(key, step)
	if d.pauseOnSeq && strings.HasSuffix(key, ":sequence") {
		d.once.Do(func() { close(d.started) })
		<-d.release
	}
	return val, err
}

func (d *pausedSequenceAndUpdateDriver) Update(key string, ttl time.Duration, update func(interface{}, bool) (interface{}, bool, error)) error {
	if d.pauseOnUpd && key == d.targetKey {
		d.once.Do(func() { close(d.started) })
		<-d.release
	}
	return d.Memory.Update(key, ttl, update)
}

// TestIssue602WatermarkRetirementBlocksInFlightOlderWriters 验证同桶后续大量失效时，仍在途的旧代写者绝不能复活已删除数据，且同桶存活键与新写者不受影响。
func TestIssue602WatermarkRetirementBlocksInFlightOlderWriters(t *testing.T) {
	for _, pauseStage := range []string{"after_generation_alloc", "before_atomic_commit"} {
		t.Run(pauseStage, func(t *testing.T) {
			raw := cacheDriver.NewMemory()
			fast := NewCache(nil, raw)

			const victim = "untagged_victim"
			targetBucket := keyInvalidationBucket(victim)

			survivor := ""
			churnKeys := make([]string, 0, maxCacheInvalidationScopes+64)
			for i := 0; len(churnKeys) < maxCacheInvalidationScopes+64 || survivor == ""; i++ {
				candidate := fmt.Sprintf("bucket_peer_%d", i)
				if keyInvalidationBucket(candidate) != targetBucket {
					continue
				}
				if survivor == "" {
					survivor = candidate
					continue
				}
				churnKeys = append(churnKeys, candidate)
			}

			if err := fast.Set(survivor, int64(40), time.Hour); err != nil {
				t.Fatal(err)
			}
			if err := fast.Set(victim, "initial", time.Hour); err != nil {
				t.Fatal(err)
			}

			slowBackend := &pausedSequenceAndUpdateDriver{
				Memory:     raw,
				pauseOnSeq: pauseStage == "after_generation_alloc",
				pauseOnUpd: pauseStage == "before_atomic_commit",
				targetKey:  victim,
				started:    make(chan struct{}),
				release:    make(chan struct{}),
			}
			slow := NewCache(nil, slowBackend)

			errCh := make(chan error, 1)
			go func() {
				errCh <- slow.Set(victim, "resurrected_stale", time.Hour)
			}()
			select {
			case <-slowBackend.started:
			case err := <-errCh:
				t.Fatalf("未到达预期暂停点: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("等待暂停点超时")
			}
			defer slowBackend.onceRelease.Do(func() { close(slowBackend.release) })

			// 旧写者在途时，同桶新失效不能挤掉旧水位。
			if err := fast.Forget(victim); err != nil {
				t.Fatalf("Forget(victim) failed: %v", err)
			}
			for i, k := range churnKeys {
				if err := fast.Forget(k); err != nil {
					t.Fatalf("churn Forget #%d (%s) failed: %v", i, k, err)
				}
			}

			slowBackend.onceRelease.Do(func() { close(slowBackend.release) })
			writeErr := <-errCh
			if !errors.Is(writeErr, ErrCacheLockLost) {
				t.Fatalf("expected paused older Set to fail with ErrCacheLockLost after watermark retirement, got %v", writeErr)
			}
			if val, found, err := fast.Get(victim); err != nil || found {
				t.Fatalf("older Set resurrected deleted key after watermark eviction! val=%#v found=%t err=%v", val, found, err)
			}

			// 同桶早期已提交且从未失效的存活键保持可读且可正常原子递增。
			if val, found, err := fast.Get(survivor); err != nil || !found || val != int64(40) {
				t.Fatalf("unrelated live key in same bucket lost visibility: val=%#v found=%t err=%v", val, found, err)
			}
			if next, err := fast.Inc(survivor, 2); err != nil || next != 42 {
				t.Fatalf("Inc on live key in retired bucket failed: next=%d err=%v", next, err)
			}

			// 新发起的写入正常分配代际并成功提交。
			if err := fast.Set(victim, "fresh_after_forget", time.Hour); err != nil {
				t.Fatalf("fresh Set after retirement failed: %v", err)
			}
			if val, found, err := fast.Get(victim); err != nil || !found || val != "fresh_after_forget" {
				t.Fatalf("fresh Set value mismatch: val=%#v found=%t err=%v", val, found, err)
			}
		})
	}
}

// 标签按并集清理，一个孤立的正向成员不能食掉另一条有双向证明的边。
func TestFlushMixedValidAndOrphanTagEdges(t *testing.T) {
	raw := cacheDriver.NewMemory()
	store := NewCache(nil, raw)
	const key = "indexed"
	valid, err := store.Tag("valid")
	if err != nil {
		t.Fatal(err)
	}
	if err := valid.Set(key, "value"); err != nil {
		t.Fatal(err)
	}
	if err := raw.Set(store.tagMetaKey("orphan"), []string{key}, 0); err != nil {
		t.Fatal(err)
	}
	view, err := store.Tag("orphan", "valid")
	if err != nil {
		t.Fatal(err)
	}
	if err := view.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.Get(key); err != nil || found {
		t.Fatalf("有双向证明的成员未失效：found=%t err=%v", found, err)
	}
	for _, tag := range []string{"orphan", "valid"} {
		if _, found, err := raw.Get(store.tagMetaKey(tag)); err != nil || found {
			t.Fatalf("标签索引 %q 未清理：found=%t err=%v", tag, found, err)
		}
	}
}

// 同一物理驱动内的命名空间各自核验原键。回收不能放行仍在存储中的旧记录。
func TestIssue602RetainPhysicalResidue(t *testing.T) {
	raw := cacheDriver.NewMemory()
	ns, err := NewNamespaceDriver(raw, "tenant:", "")
	if err != nil {
		t.Fatal(err)
	}
	c := NewCache(nil, ns)
	const stale = "residue"
	if err := c.Forget(stale); err != nil {
		t.Fatal(err)
	}
	if err := ns.Set(stale, "old", 0); err != nil {
		t.Fatal(err)
	}
	for i, n := 0, 0; n < maxCacheInvalidationScopes+1; i++ {
		key := fmt.Sprintf("peer-%d", i)
		if keyInvalidationBucket(key) != keyInvalidationBucket(stale) {
			continue
		}
		if err := c.Forget(key); err != nil {
			t.Fatal(err)
		}
		n++
	}
	if _, found, err := c.Get(stale); err != nil || found {
		t.Fatalf("回收复活了物理残留: %t %v", found, err)
	}
	if values, err := c.GetMany([]string{stale}); err != nil || len(values) != 0 {
		t.Fatalf("批量读取复活残留: %v %v", values, err)
	}
}
