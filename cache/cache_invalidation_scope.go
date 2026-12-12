package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/zhuhanxin0308/thinkgo/v3/cache/contract"
	"strconv"
	"strings"
)

const (
	// 每个精确桶与前缀桶各自有数量和字节预算；精确桶最多 64 个，不按分桶扩大失效范围。
	cacheInvalidationBuckets      = 64
	maxCacheInvalidationScopes    = 256
	maxCacheInvalidationBytes     = 256 << 10
	keyInvalidationScopePrefix    = "key:"
	prefixInvalidationScopePrefix = "prefix:"
)

// ErrCacheInvalidationCapacity 表示失效范围元数据达到安全边界，调用方可先执行全 store Flush 回收。
var ErrCacheInvalidationCapacity = contract.ErrCacheInvalidationCapacity

func keyInvalidationScope(key string) string {
	digest := sha256.Sum256([]byte(key))
	return keyInvalidationScopePrefix + hex.EncodeToString(digest[:])
}

func (c *Cache) scopedInvalidationKey() string {
	return cacheFencePrefix + cacheMetadataScope + ":prefixes"
}

func keyInvalidationBucket(key string) int {
	digest := sha256.Sum256([]byte(key))
	return int(digest[0]) % cacheInvalidationBuckets
}

func (c *Cache) keyInvalidationBucketKey(bucket int) string {
	return cacheFencePrefix + cacheMetadataScope + ":keys:" + strconv.Itoa(bucket)
}

// boundedScopeWatermarks 同时限制数量与 JSON 转义后的字节数，给文件后端的外层信封保留空间。
func boundedScopeWatermarks(watermarks map[string]interface{}) (interface{}, bool, error) {
	if !validScopeCount(watermarks) {
		return nil, false, ErrCacheInvalidationCapacity
	}
	encoded, err := json.Marshal(watermarks)
	if err != nil {
		return nil, false, err
	}
	// 预留 uint64 最长十进制代际长度，已有 scope 换代不会因为多一位数字失去容量。
	reservedBytes := len(encoded)
	for _, value := range watermarks {
		generation, err := parseFenceGenerationValue(value)
		if err != nil {
			return nil, false, err
		}
		reservedBytes += len("18446744073709551615") - len(strconv.FormatUint(generation, 10))
	}
	if reservedBytes > maxCacheInvalidationBytes {
		return nil, false, ErrCacheInvalidationCapacity
	}
	return watermarks, false, nil
}

// beginKeyInvalidation 只发布实际被删除键的水位，商品失效不会误伤会话等其他业务键。
func (c *Cache) beginKeyInvalidation(ctx context.Context, driver Driver, keys []string) (uint64, error) {
	// 非 epoch 单键删除先观察已存信封。领票后才看到的较新值可能是正常并发写入。
	var commit, origin uint64
	if len(keys) == 1 && getEpochIdentity(ctx, driver) == "" {
		raw, found, err := getCacheValueContext(ctx, driver, keys[0])
		if err != nil {
			return 0, err
		}
		if found {
			_, commit, origin, _, err = decodeCacheValueFence(raw)
			if err != nil {
				return 0, err
			}
		}
	}
	generation, err := c.nextFenceGenerationContext(ctx, driver)
	if err != nil {
		return 0, err
	}
	// 有效的新提交身份不改变旧来源。只有此前观察到的重号票、或不晚于来源的票，不能发起删除。
	if generation <= origin || generation == commit {
		return 0, ErrCacheLockLost
	}
	if err := c.publishKeyInvalidation(ctx, driver, keys, generation, tagMutationLease{}); err != nil {
		return 0, err
	}
	return generation, nil
}

// publishKeyInvalidation 用已预留的代际更新各桶，较早的清理不能抬高票号或覆盖较新的水位。
func (c *Cache) publishKeyInvalidation(ctx context.Context, driver Driver, keys []string, generation uint64, lease tagMutationLease) error {
	if backend, ok := driver.(cacheEpochExactWatermarks); ok {
		if used, err := backend.PublishEpochKeyInvalidation(ctx, keys, generation, lease.key, lease.owner); used || err != nil {
			return err
		}
	}
	window := memoryWindow(ctx, driver)
	// 普通单键发布仅写一个桶，容量或格式错误均可由同一次原子更新拒绝。
	// 多键发布仍先检查全部桶；显式租约及 epoch 驱动保持原有路径。
	if len(keys) == 1 && lease.owner == "" && getEpochIdentity(ctx, driver) == "" {
		bucket := c.keyInvalidationBucketKey(keyInvalidationBucket(keys[0]))
		err := atomicUpdateCacheValueContext(ctx, driver, bucket, 0, func(raw interface{}, found bool) (interface{}, bool, error) {
			if values, ok := raw.(map[string]any); window != nil && ok && len(values) >= maxCacheInvalidationScopes && window.ActiveCacheOperations() == 1 {
				return nil, false, errCheckMemoryFences
			}
			return updateKeyScopes(raw, found, keys, generation, window != nil, nil)
		})
		if !errors.Is(err, errCheckMemoryFences) {
			return err
		}
	}
	var retired [cacheInvalidationBuckets]map[string]memoryKeyFence
	groups := [cacheInvalidationBuckets][]string{}
	for _, key := range keys {
		bucket := keyInvalidationBucket(key)
		groups[bucket] = append(groups[bucket], key)
	}
	// 调用方持有标签变更锁；先预检所有桶，避免可预见容量不足造成半途发布。
	for bucket, keys := range groups {
		if len(keys) == 0 {
			continue
		}
		raw, found, err := getCacheValueContext(ctx, driver, c.keyInvalidationBucketKey(bucket))
		if err != nil {
			return err
		}
		retired[bucket], err = retirementCandidates(driver, window, raw)
		if err != nil {
			return err
		}
		if _, _, err := updateKeyScopes(raw, found, keys, generation, window != nil, retired[bucket]); err != nil {
			return err
		}
	}
	for bucket, keys := range groups {
		if len(keys) == 0 {
			continue
		}
		update := func(raw interface{}, found bool) (interface{}, bool, error) {
			return updateKeyScopes(raw, found, keys, generation, window != nil, retired[bucket])
		}
		key := c.keyInvalidationBucketKey(bucket)
		var err error
		if lease.owner != "" {
			err = updateLeasedTagValue(ctx, driver, lease, key, update)
		} else {
			err = atomicUpdateCacheValueContext(ctx, driver, key, 0, update)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func keyScopeWatermarks(raw interface{}, found bool, keys []string, generation uint64) (interface{}, bool, error) {
	return updateKeyScopes(raw, found, keys, generation, false, nil)
}

func updateKeyScopes(raw any, found bool, keys []string, generation uint64, memory bool, retired map[string]memoryKeyFence) (any, bool, error) {
	watermarks, err := scopeWatermarks(raw, found)
	if err != nil {
		return nil, false, err
	}
	for scope, candidate := range retired {
		if watermarks[scope] == candidate {
			delete(watermarks, scope)
		}
	}
	for _, key := range keys {
		scope := keyInvalidationScope(key)
		prior, exists := watermarks[scope]
		current, _ := parseFenceGenerationValue(prior)
		if current < generation {
			// 只按真正新增的范围扣额度；一旦不可接受，不再为剩余键构造必弃的摘要和条目。
			if !exists && !memory && len(watermarks) >= maxCacheInvalidationScopes {
				return nil, false, ErrCacheInvalidationCapacity
			}
			if memory {
				watermarks[scope] = memoryKeyFence{Key: key, Generation: generation}
			} else {
				watermarks[scope] = strconv.FormatUint(generation, 10)
			}
		}
	}
	return boundedScopeWatermarks(watermarks)
}

// scopeWatermarks 使用后端可以无损存储的字符串代际，读取时拒绝损坏的范围元数据。
func scopeWatermarks(raw interface{}, found bool) (map[string]interface{}, error) {
	if !found {
		return make(map[string]interface{}), nil
	}
	values, ok := raw.(map[string]interface{})
	if !ok || !validScopeCount(values) {
		return nil, ErrCacheFenceUnavailable
	}
	result := make(map[string]interface{}, len(values))
	for scope, value := range values {
		keyScope := strings.HasPrefix(scope, keyInvalidationScopePrefix) && len(scope) == len(keyInvalidationScopePrefix)+sha256.Size*2
		prefixScope := strings.HasPrefix(scope, prefixInvalidationScopePrefix) && len(scope) > len(prefixInvalidationScopePrefix)
		if !keyScope && !prefixScope {
			return nil, ErrCacheFenceUnavailable
		}
		if _, err := parseFenceGenerationValue(value); err != nil {
			return nil, err
		}
		result[scope] = value
	}
	return result, nil
}

func (c *Cache) beginPrefixInvalidation(ctx context.Context, driver Driver, prefix string) (uint64, error) {
	if prefix == "" {
		return c.beginFenceInvalidationContext(ctx, driver)
	}
	generation, err := c.nextFenceGenerationContext(ctx, driver)
	if err != nil {
		return 0, err
	}
	err = atomicUpdateCacheValueContext(ctx, driver, c.scopedInvalidationKey(), 0, func(raw interface{}, found bool) (interface{}, bool, error) {
		watermarks, err := scopeWatermarks(raw, found)
		if err != nil {
			return nil, false, err
		}
		for existing, value := range watermarks {
			if !strings.HasPrefix(existing, prefixInvalidationScopePrefix) {
				continue
			}
			logicalPrefix := strings.TrimPrefix(existing, prefixInvalidationScopePrefix)
			current, _ := parseFenceGenerationValue(value)
			if strings.HasPrefix(logicalPrefix, prefix) && current <= generation {
				delete(watermarks, existing)
			}
			if strings.HasPrefix(prefix, logicalPrefix) && current >= generation {
				return boundedScopeWatermarks(watermarks)
			}
		}
		watermarks[prefixInvalidationScopePrefix+prefix] = strconv.FormatUint(generation, 10)
		return boundedScopeWatermarks(watermarks)
	})
	return generation, err
}

// compactScopesAtFence 仅删除已被整 store 水位覆盖的旧范围，保留更晚并发发布的范围。
func (c *Cache) compactScopesAtFence(ctx context.Context, driver Driver, fence uint64) error {
	keys := []string{c.scopedInvalidationKey()}
	for bucket := 0; bucket < cacheInvalidationBuckets; bucket++ {
		keys = append(keys, c.keyInvalidationBucketKey(bucket))
	}
	for _, key := range keys {
		if err := c.compactScopeBucketAtFence(ctx, driver, key, fence); err != nil {
			return err
		}
	}
	return nil
}

func (c *Cache) compactScopeBucketAtFence(ctx context.Context, driver Driver, key string, fence uint64) error {
	err := atomicUpdateCacheValueContext(ctx, driver, key, 0, func(raw interface{}, found bool) (interface{}, bool, error) {
		if !found {
			return nil, false, errCacheFenceNoChange
		}
		watermarks, err := scopeWatermarks(raw, found)
		if err != nil {
			return nil, false, err
		}
		for scope, raw := range watermarks {
			generation, _ := parseFenceGenerationValue(raw)
			if generation <= fence {
				delete(watermarks, scope)
			}
		}
		if len(watermarks) == 0 {
			return nil, true, nil
		}
		return boundedScopeWatermarks(watermarks)
	})
	if errors.Is(err, errCacheFenceNoChange) {
		return nil
	}
	return err
}

// invalidationForKey 合并整 store、当前键与匹配前缀的水位，其他键的失效不参与判定。
func (c *Cache) invalidationForKey(ctx context.Context, driver Driver, key string) (uint64, error) {
	state, err := c.readKeyInvalidation(ctx, driver, key, 0, 0)
	return state.highest, err
}

type keyInvalidationState struct {
	highest uint64
	reused  bool
}

func (c *Cache) readKeyInvalidation(ctx context.Context, driver Driver, key string, origin, commit uint64) (keyInvalidationState, error) {
	exact, err := c.readExactKeyInvalidation(ctx, driver, key)
	if err != nil {
		return keyInvalidationState{}, err
	}

	raw, found, err := getCacheValueContext(ctx, driver, c.scopedInvalidationKey())
	if err != nil {
		return keyInvalidationState{}, err
	}
	watermarks, err := scopeWatermarks(raw, found)
	if err != nil {
		return keyInvalidationState{}, err
	}
	// 先读取范围，再读取全局水位；Flush 先发布全局水位再压缩范围，读取不能落入两者之间的空窗。
	global, err := c.currentInvalidationGeneration(ctx, driver)
	return summarizeKeyInvalidation(key, exact, global, watermarks, origin, commit), err
}

func (c *Cache) readExactKeyInvalidation(ctx context.Context, driver Driver, key string) (uint64, error) {
	if backend, ok := driver.(cacheEpochExactWatermarks); ok {
		exact, used, err := backend.ReadEpochKeyInvalidation(ctx, []string{key})
		if err != nil {
			return 0, err
		}
		if used {
			if len(exact) != 1 {
				return 0, ErrCacheFenceUnavailable
			}
			return exact[0], nil
		}
	}
	raw, found, err := getCacheValueContext(ctx, driver, c.keyInvalidationBucketKey(keyInvalidationBucket(key)))
	if err != nil {
		return 0, err
	}
	return exactKeyInvalidation(raw, found, key)
}

func exactKeyInvalidation(raw interface{}, found bool, key string) (uint64, error) {
	if !found {
		return 0, nil
	}
	watermarks, valid := raw.(map[string]interface{})
	if !valid {
		return 0, ErrCacheFenceUnavailable
	}
	if value, exists := watermarks[keyInvalidationScope(key)]; exists {
		return parseFenceGenerationValue(value)
	}
	return 0, nil
}

// 较高水位决定可见性，但不能抹去仍在同一键的其他适用范围中观察到的重号。
func summarizeKeyInvalidation(key string, exact, global uint64, watermarks map[string]interface{}, origin, commit uint64) keyInvalidationState {
	var state keyInvalidationState
	observe := func(watermark uint64) {
		state.highest = max(state.highest, watermark)
		if watermark > 0 && (watermark == origin || watermark == commit) {
			state.reused = true
		}
	}
	observe(exact)
	observe(global)
	for scope, value := range watermarks {
		if prefix, isPrefix := strings.CutPrefix(scope, prefixInvalidationScopePrefix); isPrefix && strings.HasPrefix(key, prefix) {
			generation, _ := parseFenceGenerationValue(value)
			observe(generation)
		}
	}
	return state
}

// visibleCacheValue 在读取边界屏蔽迟到旧写者，不能依赖仍可能暂停的写者自行回滚。
func (c *Cache) visibleCacheValue(ctx context.Context, driver Driver, key string, raw interface{}) (interface{}, bool, error) {
	return visibleCacheValueAtFence(raw, func() (uint64, error) {
		if !cacheDriverSupportsAtomicFencing(driver) {
			return 0, nil
		}
		return c.invalidationForKey(ctx, driver, key)
	})
}

func visibleCacheValueAtFence(raw interface{}, invalidationForKey func() (uint64, error)) (interface{}, bool, error) {
	value, generation, _, err := decodeCacheValueAtOrigin(raw)
	if err != nil {
		return nil, false, err
	}
	invalidation, err := invalidationForKey()
	if err != nil {
		return nil, false, err
	}
	if cacheOriginInvalidated(generation, invalidation) {
		return nil, false, nil
	}
	return value, true, nil
}

// cacheOriginInvalidated 统一读写对来源代际的判定；零水位仍允许升级前的裸值。
func cacheOriginInvalidated(origin, watermark uint64) bool {
	return watermark > 0 && origin <= watermark
}

func (c *Cache) getVisibleCacheValue(ctx context.Context, driver Driver, key string) (interface{}, bool, error) {
	verify := needsEpochReadVerification(ctx, driver)
	for range 8 {
		raw, found, err := getCacheValueContext(ctx, driver, key)
		if err != nil || !found {
			return nil, false, err
		}
		value, visible, err := c.visibleCacheValue(ctx, driver, key, raw)
		if err != nil || !visible || !verify {
			return value, visible, err
		}
		check, ok := driver.(cacheEpochVersionVerifier)
		if !ok {
			return nil, false, ErrCacheFenceUnavailable
		}
		ticket, err := epochReadReceipt(raw)
		if err != nil {
			return nil, false, err
		}
		same, used, err := check.VerifyCacheEpochVersions(ctx, []string{key}, []uint64{ticket})
		if err != nil {
			return nil, false, err
		}
		if !used || len(same) != 1 {
			return nil, false, ErrCacheFenceUnavailable
		}
		if same[0] {
			return value, true, nil
		}
	}
	return nil, false, ErrCacheLockLost
}

// clearAtFence 在发布失效水位后逐键条件删除；开始于清理之后的新写入不受影响。
func (c *Cache) clearAtFence(ctx context.Context, driver Driver, prefix string) error {
	if !cacheDriverSupportsAtomicFencing(driver) {
		if prefix == "" {
			return clearCacheDriverContext(ctx, driver)
		}
		if contextual, ok := driver.(ContextualPrefixClearer); ok {
			return contextual.ClearPrefixContext(ctx, prefix)
		}
		if clearer, ok := driver.(PrefixClearer); ok {
			return clearer.ClearPrefix(prefix)
		}
		return ErrCacheNamespaceClearUnsupported
	}
	clearer, ok := driver.(ConditionalPrefixClearer)
	if !ok {
		return ErrCacheNamespaceClearUnsupported
	}
	if validator, ok := driver.(PrefixClearValidator); ok {
		if err := validator.ValidateClearPrefix(prefix); err != nil {
			return err
		}
	}
	fence, err := c.beginPrefixInvalidation(ctx, driver, prefix)
	if err != nil {
		return err
	}
	err = clearer.ClearPrefixIfContext(ctx, prefix, nil, func(raw interface{}) (bool, error) {
		_, generation, _, err := decodeCacheValueAtOrigin(raw)
		if err != nil {
			return false, errors.Join(ErrCorruptCacheEnvelope, err)
		}
		return generation <= fence, nil
	})
	if err != nil || prefix != "" {
		return err
	}
	// 物理扫描完成后才回收精确与前缀水位；失败时保留重试所需的证据。
	return c.compactScopesAtFence(ctx, driver, fence)
}
