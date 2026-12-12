package redis

import (
	"context"
	"errors"
	"github.com/zhuhanxin0308/thinkgo/v3/cache/contract"
	"sync"
	"time"
)

const redisEpochOperationTTL = 30 * time.Second

type redisEpochContextKey struct{}

type redisEpochOperation struct {
	backend              *Redis
	view                 redisEpochView
	permission           *redisEpochWritePermission
	invalidationRevision string
	tagGuard             []string
}

func (c *Redis) epochOperation(ctx context.Context) (*redisEpochOperation, bool) {
	if ctx == nil {
		return nil, false
	}
	op, ok := ctx.Value(redisEpochContextKey{}).(*redisEpochOperation)
	return op, ok && op.backend == c
}

// beginEpochOperation pins one epoch for the callback's lifetime. The writer
// may renew, but cannot obtain a new permission when its original one dies.
func (c *Redis) beginEpochOperation(ctx context.Context, scope string, write bool) (context.Context, func(), error) {
	if ctx == nil {
		return nil, nil, ErrInvalidRedisContext
	}
	if err := contract.WithCacheLeaseCause(ctx, ctx.Err()); err != nil {
		return nil, nil, err
	}
	previous, inherited := c.epochOperation(ctx)
	var view redisEpochView
	if inherited {
		view = previous.view
		if view.anchor != c.epochAnchor(scope) {
			return nil, nil, errors.New("Redis 缓存操作不能跨 store 代际")
		}
		if previous.permission != nil && !previous.permission.available() {
			return nil, nil, ErrRedisWritePermissionLost
		}
		if !write || previous.permission != nil {
			return ctx, func() {}, nil
		}
	} else {
		var err error
		view, err = c.pinStoreEpoch(ctx, scope)
		if err != nil {
			return nil, nil, err
		}
	}
	op := &redisEpochOperation{backend: c, view: view}
	if !write {
		return context.WithValue(ctx, redisEpochContextKey{}, op), func() { c.tickEpochMaintenance(ctx, view) }, nil
	}
	permission, err := c.issueEpochWritePermission(ctx, view, redisEpochOperationTTL)
	if err != nil {
		if errors.Is(err, contract.ErrCacheWritePermissionCapacity) {
			c.tickEpochMaintenance(ctx, view)
		}
		return nil, nil, err
	}
	op.permission = &permission
	result, cancel := context.WithCancelCause(context.WithValue(ctx, redisEpochContextKey{}, op))
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		interval := redisEpochOperationTTL / 3
		if c.epochRenewInterval > 0 {
			interval = c.epochRenewInterval
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-result.Done():
				return
			case <-stop:
				return
			case <-ticker.C:
				if err := c.renewEpochWritePermission(result, permission, redisEpochOperationTTL); err != nil {
					if result.Err() != nil {
						return
					}
					permission.revoked.Store(true)
					cancel(errors.Join(ErrRedisWritePermissionLost, err))
					return
				}
			}
		}
	}()
	return result, sync.OnceFunc(func() {
		close(stop)
		<-done
		cancel(nil)
		// Cleanup is best effort; TTL limits lost release. A failed release
		// cannot change whether Redis already committed the body.
		_ = c.releaseEpochWritePermission(context.WithoutCancel(ctx), permission)
		c.tickEpochMaintenance(ctx, view)
	}), nil
}

// BeginCacheEpochOperation is the facade's optional operation capability.
// Only the explicitly configured isolated-v2 layout pins an epoch here.
func (c *Redis) BeginCacheEpochOperation(ctx context.Context, scope string, write bool) (operation context.Context, end func(), resultErr error) {
	defer func() { resultErr = c.cacheLeaseError(ctx, resultErr) }()
	if c == nil || !c.epochProfile {
		return ctx, func() {}, nil
	}
	return c.beginEpochOperation(ctx, scope, write)
}

func (v redisEpochView) lockKey(key string) string { return v.anchor + ":lock:" + v.id + ":" + key }

const redisAcquireEpochLock = redisCheckEpochPermission + `
if redis.call("SET", KEYS[3], ARGV[2], "PX", ARGV[3], "NX") then return 1 end
return -1
`
const redisReleaseEpochLock = redisCheckEpochPermission + `
if redis.call("GET", KEYS[3]) ~= ARGV[2] then return -1 end
return redis.call("DEL", KEYS[3])
`
const redisRenewEpochLock = redisCheckEpochPermission + `
if redis.call("GET", KEYS[3]) ~= ARGV[2] then return -1 end
return redis.call("PEXPIRE", KEYS[3],ARGV[3])
`

func (c *Redis) epochLockCommand(ctx context.Context, op *redisEpochOperation, script, key, owner string, ttl time.Duration) (bool, error) {
	if !op.permission.available() {
		return false, ErrRedisWritePermissionLost
	}
	result, err := c.client.Eval(ctx, script, append(op.permission.keys(), op.view.lockKey(key)), op.view.id, owner, max(1, ttl.Milliseconds())).Int64()
	if err != nil {
		return false, err
	}
	if result == 0 {
		return false, ErrRedisWritePermissionLost
	}
	return result == 1, nil
}

func (c *Redis) CacheEpochReadNeedsVerification(ctx context.Context) bool {
	_, scoped := c.epochOperation(ctx)
	return scoped
}

func (c *Redis) GuardCacheEpochInvalidation(ctx context.Context) (guarded context.Context, resultErr error) {
	defer func() { resultErr = c.cacheLeaseError(ctx, resultErr) }()
	op, scoped := c.epochOperation(ctx)
	if !scoped {
		return ctx, nil
	}
	if !op.permission.available() {
		return nil, ErrRedisWritePermissionLost
	}
	const snapshot = redisCheckEpochPermission + `return redis.call("HGET",KEYS[1],"invalidation-revision")`
	check, cancel := c.contextWithParent(ctx)
	defer cancel()
	v, err := c.client.Eval(check, snapshot, op.permission.keys(), op.view.id).Result()
	if err != nil {
		return nil, err
	}
	stamp, ok := v.(string)
	if !ok {
		return nil, ErrRedisWritePermissionLost
	}
	copy := *op
	copy.invalidationRevision = stamp
	return context.WithValue(ctx, redisEpochContextKey{}, &copy), nil
}

func (c *Redis) CacheEpochIdentity(ctx context.Context) string {
	if op, scoped := c.epochOperation(ctx); scoped {
		return op.view.id
	}
	return ""
}

func (c *Redis) UpdatePreserveTTLConditionallyContext(ctx context.Context, key string, update func(interface{}, bool) (interface{}, bool, bool, error)) error {
	return c.updateAtomicTTLPolicyContext(ctx, key, 0, update)
}

// ErrRedisEpochFacadeRequired prevents raw operations from unintentionally
// reading or writing the legacy physical layout when isolated-v2 is selected.
var ErrRedisEpochFacadeRequired = errors.New("Redis isolated-v2 必须使用 ThinkGo Cache 门面保留 store 代际")

func (c *Redis) requireEpochOperation(ctx context.Context) error {
	if c != nil && c.epochProfile {
		if _, scoped := c.epochOperation(ctx); !scoped {
			return ErrRedisEpochFacadeRequired
		}
	}
	return nil
}

func (c *Redis) BindCacheEpochTagLock(ctx context.Context, key, owner string) context.Context {
	op, scoped := c.epochOperation(ctx)
	if !scoped {
		return ctx
	}
	copy := *op
	copy.tagGuard = []string{op.view.lockKey(key), owner}
	return context.WithValue(ctx, redisEpochContextKey{}, &copy)
}

func (c *Redis) cacheLeaseError(ctx context.Context, err error) error {
	if err != nil {
		if op, scoped := c.epochOperation(ctx); scoped && op.permission != nil && !op.permission.available() &&
			(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return errors.Join(err, ErrRedisWritePermissionLost)
		}
	}
	return contract.WithCacheLeaseCause(ctx, err)
}
