package cache

import (
	"context"
	"time"
)

func cacheDriverSupportsGuardedUpdates(driver Driver) bool {
	if capability, ok := driver.(interface{ supportsGuardedUpdates() bool }); ok && !capability.supportsGuardedUpdates() {
		return false
	}
	_, supported := driver.(LockGuardedUpdater)
	return supported
}

// commitRememberValue 在后端持有租约检查的原子区间内提交，并保持标签与失效代际语义。
func (c *Cache) commitRememberValue(ctx context.Context, key string, value interface{}, ttl time.Duration, lock *Lock, origin uint64) error {
	if err := validateCacheNumber(value); err != nil {
		return err
	}
	driver, release, err := c.driver()
	if err != nil {
		return err
	}
	defer release()
	if !cacheDriverSupportsGuardedUpdates(driver) {
		return ErrCacheLockUnsupported
	}
	c.trace("SET", key)
	return c.mutateWithTagRepairContext(ctx, driver, key, func(ctx context.Context) error {
		fenced := cacheDriverUsesFencing(driver, fenceGuardedWrite)
		generation := uint64(0)
		if fenced {
			var err error
			generation, err = c.nextFenceGenerationContext(ctx, driver)
			if err != nil {
				return err
			}
			if origin > 0 {
				marker, err := c.invalidationForKey(ctx, driver, key)
				if err != nil {
					return err
				}
				if generation <= origin || cacheOriginInvalidated(origin, marker) {
					return ErrCacheLockLost
				}
			}

		}
		committed, err := driver.(LockGuardedUpdater).UpdateIfLockOwnerContext(ctx, key, ttl, lock.key, lock.owner, func(raw interface{}, found bool) (interface{}, bool, error) {
			if !fenced {
				return value, false, nil
			}
			if err := checkReplacementTicket(raw, found, generation); err != nil {
				return nil, false, err
			}
			if origin > 0 {
				if err := checkReplacementTicket(raw, found, origin); err != nil {
					return nil, false, err
				}
				return newAtomicCacheValueEnvelope(generation, origin, value), false, nil
			}
			return newCacheValueEnvelope(generation, value), false, nil
		})
		if err != nil {
			return err
		}
		if !committed {
			return ErrCacheLockLost
		}
		if fenced {
			if origin == 0 {
				origin = generation
			}
			return c.verifyAtomicFenceCommitContext(ctx, driver, key, generation, origin, false)
		}
		return nil
	})
}
