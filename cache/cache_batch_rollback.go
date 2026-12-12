package cache

import (
	"context"
	"errors"
	"time"
)

type cacheBatchSnapshot struct {
	key      string
	value    interface{}
	found    bool
	expiry   time.Time
	captured bool
}

// 检查批次是否仍可能拥有当前值。替换写的来源就是提交票，同票异源足以证明序列重发。
func batchOwnsStoredValue(raw interface{}, found bool, generation uint64) (bool, error) {
	if !found {
		return false, nil
	}
	_, current, origin, enveloped, err := decodeCacheValueFence(raw)
	if err != nil || !enveloped || current != generation {
		return false, err
	}
	if origin != generation {
		return false, errCacheReplacementTicketReused
	}
	return true, nil
}

// rollbackCacheBatchSnapshot 只恢复仍由失败批次拥有的值，其他请求的新代际或删除均保持不变。
func rollbackCacheBatchSnapshot(ctx context.Context, updater ExpiryAtomicUpdater, previous cacheBatchSnapshot, generation uint64) error {
	var reused bool
	err := updater.UpdateWithExpiryContext(ctx, previous.key, 0, func(raw interface{}, found bool, _ time.Time) (interface{}, bool, *time.Time, error) {
		if reused {
			return nil, false, nil, errCacheReplacementTicketReused
		}
		owned, err := batchOwnsStoredValue(raw, found, generation)
		if err != nil {
			reused = errors.Is(err, errCacheReplacementTicketReused)
			return nil, false, nil, err
		}
		if !owned {
			return nil, false, nil, errCacheFenceNoChange
		}
		if !previous.found {
			return nil, true, nil, nil
		}
		// 按原样恢复，使裸值仍按代际零判断可见性，旧信封也保留原来的来源和提交代际。
		return previous.value, false, &previous.expiry, nil
	})
	// 驱动可能只报告传输错误，已经在原子回调观察到的重号仍须停止整批补偿。
	if reused && !errors.Is(err, errCacheReplacementTicketReused) {
		return errors.Join(errCacheReplacementTicketReused, err)
	}
	if errors.Is(err, errCacheReplacementTicketReused) {
		return err
	}
	if errors.Is(err, errCacheFenceNoChange) {
		return nil
	}
	return err
}
