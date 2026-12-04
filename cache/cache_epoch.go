package cache

import (
	"context"
	"github.com/zhuhanxin0308/thinkgo/v3/cache/contract"
	"slices"
)

type cacheEpochOperator interface {
	BeginCacheEpochOperation(context.Context, string, bool) (context.Context, func(), error)
}

func (c *Cache) beginEpochOperation(ctx context.Context, driver Driver, write bool) (context.Context, func(), error) {
	if scoped, ok := driver.(cacheEpochOperator); ok {
		return scoped.BeginCacheEpochOperation(ctx, c.fenceSequenceKey(), write)
	}
	return ctx, func() {}, nil
}

// BeginCacheEpochOperation forwards the fully encoded store identity rather
// than treating independent namespaces as a shared Redis generation domain.
func (driver *NamespaceDriver) BeginCacheEpochOperation(ctx context.Context, scope string, write bool) (context.Context, func(), error) {
	if scoped, ok := driver.driver.(cacheEpochOperator); ok {
		return scoped.BeginCacheEpochOperation(ctx, driver.key(scope), write)
	}
	return ctx, func() {}, nil
}

type cacheEpochExactWatermarks interface {
	PublishEpochKeyInvalidation(context.Context, []string, uint64, string, string) (bool, error)
	ReadEpochKeyInvalidation(context.Context, []string) ([]uint64, bool, error)
}

func (d *NamespaceDriver) PublishEpochKeyInvalidation(ctx context.Context, keys []string, generation uint64, lockKey, owner string) (bool, error) {
	next, ok := d.driver.(cacheEpochExactWatermarks)
	if !ok {
		return false, nil
	}
	mapped := make([]string, len(keys))
	for i, key := range keys {
		mapped[i] = d.key(key)
	}
	if lockKey != "" {
		lockKey = d.key(lockKey)
	}
	return next.PublishEpochKeyInvalidation(ctx, mapped, generation, lockKey, owner)
}

func (d *NamespaceDriver) ReadEpochKeyInvalidation(ctx context.Context, keys []string) ([]uint64, bool, error) {
	next, ok := d.driver.(cacheEpochExactWatermarks)
	if !ok {
		return nil, false, nil
	}
	mapped := make([]string, len(keys))
	for i, key := range keys {
		mapped[i] = d.key(key)
	}
	return next.ReadEpochKeyInvalidation(ctx, mapped)
}

type cacheEpochReadVerification interface {
	CacheEpochReadNeedsVerification(context.Context) bool
}

func needsEpochReadVerification(ctx context.Context, driver Driver) bool {
	guard, ok := driver.(cacheEpochReadVerification)
	return ok && guard.CacheEpochReadNeedsVerification(ctx)
}

func (d *NamespaceDriver) CacheEpochReadNeedsVerification(ctx context.Context) bool {
	return needsEpochReadVerification(ctx, d.driver)
}

type cacheEpochVersionVerifier interface {
	VerifyCacheEpochVersions(context.Context, []string, []uint64) ([]bool, bool, error)
}

func (d *NamespaceDriver) VerifyCacheEpochVersions(ctx context.Context, keys []string, tickets []uint64) ([]bool, bool, error) {
	verifier, ok := d.driver.(cacheEpochVersionVerifier)
	if !ok {
		return nil, false, nil
	}
	mapped := make([]string, len(keys))
	for i, key := range keys {
		mapped[i] = d.key(key)
	}
	return verifier.VerifyCacheEpochVersions(ctx, mapped, tickets)
}

func epochReadReceipt(raw interface{}) (uint64, error) {
	_, ticket, _, fenced, err := decodeCacheValueFence(raw)
	if err != nil {
		return 0, err
	}
	if !fenced {
		return 0, ErrCorruptCacheEnvelope
	}
	return ticket, nil
}

// A second snapshot follows the watermarks but needs only the commit receipt,
// not the payload. A physically deleted old record cannot become visible
// merely because its old watermark was retired meanwhile.
func (c *Cache) confirmEpochBatchVersions(ctx context.Context, driver Driver, values, prior map[string]interface{}) error {
	verifier, ok := driver.(cacheEpochVersionVerifier)
	if !ok {
		return ErrCacheFenceUnavailable
	}
	keys := make([]string, 0, len(prior))
	for key := range prior {
		keys = append(keys, key)
	}
	for window := range slices.Chunk(keys, batchTicketReadWindow) {
		versions := make([]uint64, len(window))
		for i, key := range window {
			v, err := epochReadReceipt(prior[key])
			if err != nil {
				return err
			}
			versions[i] = v
		}
		ok, used, err := verifier.VerifyCacheEpochVersions(ctx, window, versions)
		if err != nil {
			return err
		}
		if !used || len(ok) != len(window) {
			return ErrCacheFenceUnavailable
		}
		for i, key := range window {
			if ok[i] {
				continue
			}
			value, found, err := c.getVisibleCacheValue(ctx, driver, key)
			if err != nil {
				return err
			}
			if found {
				values[key] = value
			} else {
				delete(values, key)
			}
		}
	}
	return nil
}

type cacheEpochInvalidationGuard interface {
	GuardCacheEpochInvalidation(context.Context) (context.Context, error)
}

func guardEpochInvalidation(ctx context.Context, driver Driver) (context.Context, error) {
	if d, ok := driver.(cacheEpochInvalidationGuard); ok {
		return d.GuardCacheEpochInvalidation(ctx)
	}
	return ctx, nil
}

func (d *NamespaceDriver) GuardCacheEpochInvalidation(ctx context.Context) (context.Context, error) {
	return guardEpochInvalidation(ctx, d.driver)
}

type epochTTLUpdater interface {
	UpdatePreserveTTLConditionallyContext(context.Context, string, func(interface{}, bool) (interface{}, bool, bool, error)) error
}

func atomicUpdateCacheValueConditionalTTLEpoch(ctx context.Context, d Driver, key string, update func(interface{}, bool) (interface{}, bool, bool, error)) error {
	if updater, ok := d.(epochTTLUpdater); ok {
		return updater.UpdatePreserveTTLConditionallyContext(ctx, key, update)
	}
	return atomicUpdateCacheValueConditionalTTL(d, key, update)
}
func (d *NamespaceDriver) UpdatePreserveTTLConditionallyContext(ctx context.Context, key string, update func(interface{}, bool) (interface{}, bool, bool, error)) error {
	return atomicUpdateCacheValueConditionalTTLEpoch(ctx, d.driver, d.key(key), update)
}

type cacheEpochIdentity interface {
	CacheEpochIdentity(context.Context) string
}

func getEpochIdentity(ctx context.Context, d Driver) string {
	if scoped, ok := d.(cacheEpochIdentity); ok {
		return scoped.CacheEpochIdentity(ctx)
	}
	return ""
}
func (d *NamespaceDriver) CacheEpochIdentity(ctx context.Context) string {
	return getEpochIdentity(ctx, d.driver)
}

func (c *Cache) probeRemember(ctx context.Context, key string) (context.Context, func(), string, interface{}, bool, error) {
	driver, release, err := c.driver()
	if err != nil {
		return nil, nil, "", nil, false, err
	}
	defer release()
	pinned, end, err := c.beginEpochOperation(ctx, driver, false)
	if err != nil {
		return nil, nil, "", nil, false, err
	}
	c.trace("GET", key)
	v, found, err := c.getCacheValueAndRepairContext(pinned, driver, key)
	return pinned, end, getEpochIdentity(pinned, driver), v, found, err
}

func (c *Cache) epochRememberWriter(ctx context.Context) (context.Context, func(), error) {
	driver, release, err := c.driver()
	if err != nil {
		return nil, nil, err
	}
	defer release()
	return c.beginEpochOperation(ctx, driver, true)
}

type cacheEpochTagLockBinder interface {
	BindCacheEpochTagLock(context.Context, string, string) context.Context
}

func bindEpochTagLock(ctx context.Context, d Driver, key, owner string) context.Context {
	if binder, ok := d.(cacheEpochTagLockBinder); ok {
		return binder.BindCacheEpochTagLock(ctx, key, owner)
	}
	return ctx
}
func (d *NamespaceDriver) BindCacheEpochTagLock(ctx context.Context, key, owner string) context.Context {
	return bindEpochTagLock(ctx, d.driver, d.key(key), owner)
}

func cacheOperationContextError(ctx context.Context) error {
	return contract.WithCacheLeaseCause(ctx, ctx.Err())
}

// ErrCacheWritePermissionCapacity indicates the backend cannot admit another
// live operation until expired permissions are safely retired.
var ErrCacheWritePermissionCapacity = contract.ErrCacheWritePermissionCapacity
