package cache

import (
	"context"
	"strconv"
	"time"
)

// A first fast probe serves hits without reserving a sequence number. On a
// miss, separate flights at the key's invalidation boundary. The leader takes
// an origin before reading the authoritative miss and running business code.
func (c *Cache) rememberFlightWatermark(ctx context.Context, key string) (uint64, error) {
	driver, release, err := c.driver()
	if err != nil {
		return 0, err
	}
	defer release()
	if !cacheDriverSupportsAtomicFencing(driver) {
		return 0, nil
	}
	return c.invalidationForKey(ctx, driver, key)
}

func rememberFlightKey(namespace, key string, watermark uint64) string {
	identity := namespace + "\x00" + key
	if watermark == 0 {
		return identity
	}
	return identity + "\x00" + strconv.FormatUint(watermark, 10)
}

func (c *Cache) reserveRememberOrigin(ctx context.Context, key string, flightWatermark uint64) (uint64, error) {
	driver, release, err := c.driver()
	if err != nil {
		return 0, err
	}
	defer release()
	if !cacheDriverSupportsAtomicFencing(driver) {
		return 0, nil
	}
	generation, err := c.nextFenceGenerationContext(ctx, driver)
	if err != nil {
		return 0, err
	}
	current, err := c.invalidationForKey(ctx, driver, key)
	if err != nil {
		return 0, err
	}
	if current != flightWatermark || cacheOriginInvalidated(generation, current) {
		return 0, ErrCacheLockLost
	}
	return generation, nil
}

func (c *Cache) commitRememberAtOrigin(ctx context.Context, key string, value interface{}, ttl time.Duration, origin uint64) error {
	if origin == 0 {
		return c.SetContext(ctx, key, value, ttl)
	}
	driver, release, err := c.driver()
	if err != nil {
		return err
	}
	defer release()
	c.trace("SET", key)
	return c.mutateWithTagRepairContext(ctx, driver, key, func(ctx context.Context) error {
		invalidation, err := c.invalidationForKey(ctx, driver, key)
		if err != nil {
			return err
		}
		if cacheOriginInvalidated(origin, invalidation) {
			return ErrCacheLockLost
		}
		// 分开来源与提交票：失效以回调前来源判断，覆盖以真正提交时的唯一票验证。
		// 如果回调期间序列重置且可观察到回退，不得用早期票覆盖幸存数据。
		commit, err := c.nextFenceGenerationContext(ctx, driver)
		if err != nil {
			return err
		}
		if commit <= origin {
			return ErrCacheLockLost
		}
		if err := validateCacheNumber(value); err != nil {
			return err
		}
		err = atomicUpdateCacheValueContext(ctx, driver, key, ttl, func(raw interface{}, found bool) (interface{}, bool, error) {
			if err := checkReplacementTicket(raw, found, origin); err != nil {
				return nil, false, err
			}
			if err := checkReplacementTicket(raw, found, commit); err != nil {
				return nil, false, err
			}
			return newAtomicCacheValueEnvelope(commit, origin, value), false, nil
		})
		if err != nil {
			return err
		}
		return c.verifyAtomicFenceCommitContext(ctx, driver, key, commit, origin, false)
	})
}
