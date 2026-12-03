package cache

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/zhuhanxin0308/thinkgo/v3/cache/contract"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/zhuhanxin0308/thinkgo/v3/debug"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/cachekey"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/cleanup"
)

const (
	defaultStoreName   = "default"
	tagMetaPrefix      = cachekey.TagMetadataPrefix
	tagReversePrefix   = cachekey.TagReverseMetadataPrefix
	cacheFencePrefix   = "__thinkgo_cache_fence__:"
	lockKeyPrefix      = "__thinkgo_lock__:"
	defaultLockTTL     = 10 * time.Second
	maxLockTTL         = 24 * time.Hour
	tagMutationLockTTL = 30 * time.Second
	tagMutationWait    = 200 * time.Millisecond
	rememberLockWait   = 5 * time.Second
	lockRetryInterval  = 5 * time.Millisecond
	// MaxCacheTTL 是缓存值和默认过期配置支持的最长时长。
	MaxCacheTTL          = 100 * 365 * 24 * time.Hour
	maxCacheKeyBytes     = cachekey.MaxLogicalKeyBytes
	maxCacheTagBytes     = 128
	maxTagMembers        = 10000
	maxTagsPerCacheKey   = 64
	maxCacheBatchEntries = 10000
)

// cacheMetadataScope 属于驱动的实际键空间，不属于 facade 的注册名称。
// 保留原默认视图的编码；不同 store 必须由独立驱动或 namespace 隔离。
// 别名与注册顺序不会改变同一实际 store 的持久控制身份。
const cacheMetadataScope = defaultStoreName

var (
	cacheStorePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

	// ErrCacheDriverNotConfigured 表示当前 store 没有可用驱动。
	ErrCacheDriverNotConfigured = errors.New("缓存驱动未配置")
	// ErrCacheStoreNotFound 表示请求的 store 未注册。
	ErrCacheStoreNotFound = errors.New("缓存 store 不存在")
	// ErrCacheStoreExists 表示同名 store 已绑定到另一个驱动。
	ErrCacheStoreExists = errors.New("缓存 store 已存在")
	// ErrInvalidCacheStore 表示 store 名称或驱动无效。
	ErrInvalidCacheStore = errors.New("缓存 store 非法")
	// ErrInvalidCacheKey 表示缓存键为空、过长或包含控制字符。
	ErrInvalidCacheKey = errors.New("缓存键非法")
	// ErrReservedCacheKey 表示业务代码尝试使用框架内部命名空间。
	ErrReservedCacheKey = errors.New("缓存键使用了内部保留前缀")
	// ErrInvalidCacheTag 表示标签为空、过长、数量超限或包含非法字符。
	ErrInvalidCacheTag = errors.New("缓存标签非法")
	// ErrInvalidCacheTTL 表示缓存或锁的过期时间不在允许范围。
	ErrInvalidCacheTTL = errors.New("缓存过期时间非法")
	// ErrInvalidCounterStep 表示 Inc/Dec 使用了负步长。
	ErrInvalidCounterStep = errors.New("缓存计数步长非法")
	// ErrNilRememberCallback 表示 Remember 没有提供加载函数。
	ErrNilRememberCallback = errors.New("Remember 回调不能为空")
	// ErrCacheLockUnsupported 表示当前驱动不支持锁。
	ErrCacheLockUnsupported = errors.New("缓存驱动不支持锁")
	// ErrCacheLockBusy 表示在限定等待窗口内未能获得缓存锁。
	ErrCacheLockBusy = errors.New("缓存锁忙")
	// ErrCacheLockLost 表示临界区结束时锁已经过期或被替换。
	ErrCacheLockLost = contract.ErrCacheLockLost
	// ErrInvalidCacheLock 表示锁键或 owner 创建失败。
	ErrInvalidCacheLock = errors.New("缓存锁非法")
	// ErrCorruptTagMetadata 表示标签元数据类型或成员内容损坏。
	ErrCorruptTagMetadata = errors.New("缓存标签元数据损坏")
	// ErrCacheClosed 表示缓存管理器已经关闭。
	ErrCacheClosed = errors.New("缓存管理器已关闭")
	// ErrCacheBatchTooLarge 表示批量缓存操作超过了单次资源预算。
	ErrCacheBatchTooLarge = errors.New("缓存批量操作过大")
	// ErrInvalidCacheContext 表示缓存上下文为空。
	ErrInvalidCacheContext = errors.New("缓存上下文无效")
)

// DistributedLocker 定义缓存驱动可选实现的分布式或进程级锁能力。
type DistributedLocker interface {
	AcquireLock(key string, owner string, ttl time.Duration) (bool, error)
	ReleaseLock(key string, owner string) (bool, error)
}

// LockRenewer 定义驱动可选的锁租约续期能力。
type LockRenewer interface {
	RenewLock(key string, owner string, ttl time.Duration) (bool, error)
}

type cacheResourceIdentified interface {
	CacheResourceIdentity() string
}

type cacheState struct {
	stores      map[string]Driver
	storeTTLs   map[string]time.Duration
	storesMu    sync.RWMutex
	operationMu sync.RWMutex
	tagMu       sync.RWMutex
	rememberMu  sync.Mutex
	remembering map[string]*rememberCall
	closeOnce   sync.Once
	closeErr    error
	closed      bool

	// rememberNamespaces 仅用于本管理器的合并加载，不进入持久化元数据。
	rememberNamespaces map[string]string
}

// Cache 是缓存管理器，同时承担 store、标签、合并加载和锁的统一入口。
type Cache struct {
	state     *cacheState
	storeName string
	debug     *debug.Debug
}

// StoreOptions 定义已注册缓存视图的默认有效期。
// Prefix 和 TagPrefix 在注册前传给 NewNamespaceDriver，ConfigureStore 会拒绝这两个字段的非空值。
type StoreOptions struct {
	Prefix    string
	Expire    time.Duration
	TagPrefix string
}

// Lock 表示一个有 owner 校验和 TTL 的缓存锁。
type Lock struct {
	cache    *Cache
	key      string
	ttl      time.Duration
	owner    string
	mutex    sync.Mutex
	acquired bool
}

// NewCache 创建缓存管理器；空驱动会在首次操作时返回明确错误。
// trace 只绑定返回的兼容 facade，不进入共享 state；请求代码应优先使用 WithDebug 派生私有 facade。
func NewCache(trace *debug.Debug, driver Driver) *Cache {
	state := &cacheState{
		stores:             make(map[string]Driver),
		storeTTLs:          make(map[string]time.Duration),
		rememberNamespaces: make(map[string]string),
		remembering:        make(map[string]*rememberCall),
	}
	if !isNilCacheDriver(driver) {
		state.stores[defaultStoreName] = driver
		state.rememberNamespaces[defaultStoreName] = defaultStoreName
	}
	return &Cache{state: state, storeName: defaultStoreName, debug: trace}
}

// WithDebug 返回绑定指定请求 collector 的轻量 facade，并继续共享驱动、Store 与生命周期状态。
// Cache facade 在构造后应视为不可变对象，可安全地由单个请求及其派生 Store、Tag 使用。
func (c *Cache) WithDebug(collector *debug.Debug) *Cache {
	if c == nil {
		return nil
	}
	if c.debug == collector {
		return c
	}
	requestCache := *c
	requestCache.debug = collector
	return &requestCache
}

// RegisterStore 注册具名缓存 store；同一可识别驱动实例的别名共享合并加载组。
func (c *Cache) RegisterStore(name string, driver Driver) error {
	if c == nil || c.state == nil {
		return ErrCacheDriverNotConfigured
	}
	if !cacheStorePattern.MatchString(name) || isNilCacheDriver(driver) {
		return fmt.Errorf("%w: %q", ErrInvalidCacheStore, name)
	}
	c.state.storesMu.Lock()
	defer c.state.storesMu.Unlock()
	if c.state.closed {
		return ErrCacheClosed
	}
	if existing, exists := c.state.stores[name]; exists {
		if sameCacheDriver(existing, driver) {
			return nil
		}
		return fmt.Errorf("%w: %s", ErrCacheStoreExists, name)
	}
	rememberNamespace := name
	newResource, newResourceOK := cacheDriverResourceIdentity(driver)
	for existingName, existingDriver := range c.state.stores {
		if sameCacheDriver(existingDriver, driver) {
			// 已有别名都持有同一组值；后来注册的名称不能改变进行中的加载身份。
			rememberNamespace = c.state.rememberNamespaces[existingName]
			continue
		}
		if newResourceOK {
			existingResource, existingResourceOK := cacheDriverResourceIdentity(existingDriver)
			if existingResourceOK && existingResource == newResource {
				return fmt.Errorf("%w: %s 与 %s 共享后端 namespace", ErrCacheStoreExists, existingName, name)
			}
		}
	}
	c.state.stores[name] = driver
	c.state.rememberNamespaces[name] = rememberNamespace
	return nil
}

// ConfigureStore 设置指定缓存视图的默认有效期。键空间在注册驱动前确定。
func (c *Cache) ConfigureStore(name string, options StoreOptions) error {
	if c == nil || c.state == nil {
		return ErrCacheDriverNotConfigured
	}
	if !cacheStorePattern.MatchString(name) {
		return fmt.Errorf("%w: %q", ErrInvalidCacheStore, name)
	}
	if err := validateCacheTTL(options.Expire); err != nil {
		return err
	}
	if err := validateNamespacePrefixes(options.Prefix, options.TagPrefix); err != nil {
		return err
	}
	if options.Prefix != "" || options.TagPrefix != "" {
		return fmt.Errorf("%w: 请在注册前通过 NewNamespaceDriver 设置 Prefix 和 TagPrefix", ErrInvalidCacheStore)
	}
	c.state.storesMu.Lock()
	defer c.state.storesMu.Unlock()
	if c.state.closed {
		return ErrCacheClosed
	}
	if _, exists := c.state.stores[name]; !exists {
		return fmt.Errorf("%w: %s", ErrCacheStoreNotFound, name)
	}
	c.state.storeTTLs[name] = options.Expire
	return nil
}

// Store 返回指定 store 的不可变视图；未知名称不会静默回退。
func (c *Cache) Store(name string) (*Cache, error) {
	if c == nil || c.state == nil {
		return nil, ErrCacheDriverNotConfigured
	}
	if !cacheStorePattern.MatchString(name) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidCacheStore, name)
	}
	c.state.storesMu.RLock()
	defer c.state.storesMu.RUnlock()
	if c.state.closed {
		return nil, ErrCacheClosed
	}
	driver, exists := c.state.stores[name]
	if !exists || isNilCacheDriver(driver) {
		return nil, fmt.Errorf("%w: %s", ErrCacheStoreNotFound, name)
	}
	return &Cache{state: c.state, storeName: name, debug: c.debug}, nil
}

// Tag 创建去重后的标签缓存视图。
func (c *Cache) Tag(tags ...string) (*TaggedCache, error) {
	if c == nil || c.state == nil {
		return nil, ErrCacheDriverNotConfigured
	}
	if len(tags) == 0 {
		return nil, ErrInvalidCacheTag
	}
	filtered := make([]string, 0, len(tags))
	seen := make(map[string]bool, len(tags))
	for _, tag := range tags {
		if err := validateCacheTag(tag); err != nil {
			return nil, err
		}
		if !seen[tag] {
			seen[tag] = true
			filtered = append(filtered, tag)
		}
	}
	if len(filtered) > maxTagsPerCacheKey {
		return nil, fmt.Errorf("%w: 单键标签超过 %d", ErrInvalidCacheTag, maxTagsPerCacheKey)
	}
	_, release, err := c.driver()
	if err != nil {
		return nil, err
	}
	release()
	return &TaggedCache{cache: c, tags: filtered}, nil
}

// Lock 创建缓存锁；ttl 为 0 时使用默认值，负数和超长 TTL 会被拒绝。
func (c *Cache) Lock(key string, ttl time.Duration) (*Lock, error) {
	if err := validatePublicCacheKey(key); err != nil {
		return nil, err
	}
	if ttl == 0 {
		ttl = defaultLockTTL
	}
	if ttl < 0 || ttl > maxLockTTL {
		return nil, fmt.Errorf("%w: %s", ErrInvalidCacheTTL, ttl)
	}
	_, release, err := c.driver()
	if err != nil {
		return nil, err
	}
	release()
	owner, err := newLockOwner(cacheMetadataScope)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidCacheLock, err)
	}
	return &Lock{cache: c, key: lockKeyPrefix + key, ttl: ttl, owner: owner}, nil
}

// Get 获取缓存值，并通过 found 区分未命中和命中的 nil。
func (c *Cache) Get(key string) (interface{}, bool, error) {
	return c.GetContext(context.Background(), key)
}

// GetContext 读取缓存并在支持时把调用方上下文传递给驱动。
func (c *Cache) GetContext(ctx context.Context, key string) (interface{}, bool, error) {
	if ctx == nil {
		return nil, false, ErrInvalidCacheContext
	}
	if err := cacheOperationContextError(ctx); err != nil {
		return nil, false, err
	}
	if err := validatePublicCacheKey(key); err != nil {
		return nil, false, err
	}
	driver, release, err := c.driver()
	if err != nil {
		return nil, false, err
	}
	defer release()

	ctx, endEpoch, err := c.beginEpochOperation(ctx, driver, false)
	if err != nil {
		return nil, false, err
	}
	defer endEpoch()
	c.trace("GET", key)
	return c.getCacheValueAndRepairContext(ctx, driver, key)
}

// Set 设置缓存值；省略 ttl 时使用 store 的 expire，显式 0 表示永不过期。
func (c *Cache) Set(key string, value interface{}, ttl ...time.Duration) error {
	return c.SetContext(context.Background(), key, value, ttl...)
}

// SetContext 写入缓存并在支持时把调用方上下文传递给驱动。
func (c *Cache) SetContext(ctx context.Context, key string, value interface{}, ttl ...time.Duration) error {
	if ctx == nil {
		return ErrInvalidCacheContext
	}
	if err := cacheOperationContextError(ctx); err != nil {
		return err
	}
	if err := validatePublicCacheKey(key); err != nil {
		return err
	}
	resolvedTTL, err := c.resolveTTL(ttl)
	if err != nil {
		return err
	}
	driver, release, err := c.driver()
	if err != nil {
		return err
	}
	defer release()

	ctx, endEpoch, err := c.beginEpochOperation(ctx, driver, true)
	if err != nil {
		return err
	}
	defer endEpoch()
	c.trace("SET", key)
	return c.setCacheValueWithFenceContext(ctx, driver, key, value, resolvedTTL)
}

// Has 判断未过期键是否存在。
func (c *Cache) Has(key string) (bool, error) {
	return c.HasContext(context.Background(), key)
}

// HasContext 检查缓存键，并在驱动支持时透传请求上下文。
func (c *Cache) HasContext(ctx context.Context, key string) (bool, error) {
	if ctx == nil {
		return false, ErrInvalidCacheContext
	}
	if err := cacheOperationContextError(ctx); err != nil {
		return false, err
	}
	if err := validatePublicCacheKey(key); err != nil {
		return false, err
	}
	driver, release, err := c.driver()
	if err != nil {
		return false, err
	}
	defer release()

	ctx, endEpoch, err := c.beginEpochOperation(ctx, driver, false)
	if err != nil {
		return false, err
	}
	defer endEpoch()
	c.trace("HAS", key)
	return c.hasCacheValueAndRepairContext(ctx, driver, key)
}

// Forever 永久写入缓存。
func (c *Cache) Forever(key string, value interface{}) error {
	return c.Set(key, value, 0)
}

// Flush 清空当前 store 的数据和标签元数据，但保留锁。
func (c *Cache) Flush() error {
	return c.FlushContext(context.Background())
}

// FlushContext 清空当前 store，并在支持时透传请求上下文。
func (c *Cache) FlushContext(ctx context.Context) error {
	if ctx == nil {
		return ErrInvalidCacheContext
	}
	if err := cacheOperationContextError(ctx); err != nil {
		return err
	}
	driver, release, err := c.driver()
	if err != nil {
		return err
	}
	defer release()
	c.trace("FLUSH", "*")
	return c.withTagMutationLockContext(ctx, driver, func(ctx context.Context) error {
		c.state.tagMu.Lock()
		defer c.state.tagMu.Unlock()
		return c.clearAtFence(ctx, driver, "")
	})
}

// Remember 合并同进程内同 store、同 key 的并发未命中加载。
func (c *Cache) Remember(key string, ttl time.Duration, callback func() (interface{}, error)) (interface{}, error) {
	return c.RememberContext(context.Background(), key, ttl, callback)
}

// RememberContext 合并并发加载。只要仍有调用方等待，框架的二次读取和写回就继续。
// 回调在首个调用者的协程运行，其返回的错误会传给仍在等待的调用方。
// 成功结果与回调原值、存储值及其他调用者隔离；无法安全复制的值在写回前返回 ErrInvalidCacheValue。
func (c *Cache) RememberContext(ctx context.Context, key string, ttl time.Duration, callback func() (interface{}, error)) (interface{}, error) {
	if ctx == nil {
		return nil, ErrInvalidCacheContext
	}
	if err := cacheOperationContextError(ctx); err != nil {
		return nil, err
	}
	if callback == nil {
		return nil, ErrNilRememberCallback
	}
	if err := validatePublicCacheKey(key); err != nil {
		return nil, err
	}
	if err := validateCacheTTL(ttl); err != nil {
		return nil, err
	}
	pinned, end, epoch, value, found, err := c.probeRemember(ctx, key)
	if end != nil {
		defer end()
	}
	if err != nil || found {
		return copyRememberResult(value, err)
	}
	ctx = pinned
	c.state.storesMu.RLock()
	rememberNamespace := c.state.rememberNamespaces[c.storeName]
	c.state.storesMu.RUnlock()
	watermark, err := c.rememberFlightWatermark(ctx, key)
	if err != nil {
		return nil, err
	}
	callKey := rememberFlightKey(rememberNamespace, key, watermark)
	if epoch != "" {
		callKey += "\x00" + epoch
	}
	value, err = c.state.doRememberContext(ctx, callKey, func(call *rememberCall) (interface{}, error) {
		writeCtx := call.activeContext()
		if epoch != "" {
			var done func()
			var err error
			writeCtx, done, err = c.epochRememberWriter(writeCtx)
			if err != nil {
				return nil, err
			}
			defer done()
		}
		origin, err := c.reserveRememberOrigin(writeCtx, key, watermark)
		if err != nil {
			return nil, err
		}
		if value, found, err := c.GetContext(writeCtx, key); err != nil || found {
			return copyRememberResult(value, err)
		}
		_ = call.activeContext()
		if err := cacheOperationContextError(writeCtx); err != nil {
			return nil, err
		}
		value, err := callback()
		if err != nil {
			call.callbackFailed = true
			return nil, err
		}
		private, stored, err := prepareRememberValue(value)
		if err != nil {
			return nil, err
		}
		_ = call.activeContext()
		if err = c.commitRememberAtOrigin(writeCtx, key, stored, ttl, origin); err != nil {
			return nil, contract.WithCacheLeaseCause(writeCtx, err)
		}
		return private, nil
	})
	return copyRememberResult(value, err)
}

// RememberWithLock 在缓存未命中时使用驱动锁跨管理器合并加载；不支持锁的驱动会明确失败。
// 驱动必须同时支持 DistributedLocker、LockRenewer 与 LockGuardedUpdater，才能原子校验 owner 并写回。
// 不具备安全提交能力的自定义驱动在执行加载回调前返回 ErrCacheLockUnsupported。
func (c *Cache) RememberWithLock(key string, ttl, lockTTL time.Duration, callback func() (interface{}, error)) (value interface{}, resultErr error) {
	return c.RememberWithLockContext(context.Background(), key, ttl, lockTTL, callback)
}

// RememberWithLockContext 在缓存未命中时支持可取消的分布式锁等待与写回。
// 成功结果同样使用独立快照，不支持的值在租约保护写回前返回 ErrInvalidCacheValue。
func (c *Cache) RememberWithLockContext(ctx context.Context, key string, ttl, lockTTL time.Duration, callback func() (interface{}, error)) (value interface{}, resultErr error) {
	if ctx == nil {
		return nil, ErrInvalidCacheContext
	}
	if callback == nil {
		return nil, ErrNilRememberCallback
	}
	if err := validatePublicCacheKey(key); err != nil {
		return nil, err
	}
	if err := validateCacheTTL(ttl); err != nil {
		return nil, err
	}
	pinned, end, epoch, initial, found, err := c.probeRemember(ctx, key)
	if end != nil {
		defer end()
	}
	if err != nil || found {
		return copyRememberResult(initial, err)
	}
	ctx = pinned
	driver, releaseDriver, driverErr := c.driver()
	if driverErr != nil {
		return nil, driverErr
	}
	_, lockerSupported := driver.(DistributedLocker)
	_, renewerSupported := driver.(LockRenewer)
	guardedSupported := cacheDriverSupportsGuardedUpdates(driver)
	releaseDriver()
	if !lockerSupported || !renewerSupported || !guardedSupported {
		return nil, ErrCacheLockUnsupported
	}
	if epoch != "" {
		var done func()
		ctx, done, err = c.epochRememberWriter(ctx)
		if err != nil {
			return nil, err
		}
		defer done()
	}
	lock, err := c.Lock(key, lockTTL)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(rememberLockWait)
	retryCeiling := lockRetryInterval
	for {
		if err := cacheOperationContextError(ctx); err != nil {
			return nil, err
		}
		if !time.Now().Before(deadline) {
			return nil, ErrCacheLockBusy
		}
		acquired, acquireErr := lock.AcquireContext(ctx)
		if acquireErr != nil {
			return nil, acquireErr
		}
		if acquired {
			break
		}
		delay := rememberRetryDelay(retryCeiling, time.Until(deadline))
		if delay <= 0 {
			return nil, ErrCacheLockBusy
		}
		retryCeiling = min(retryCeiling*2, maximumRememberRetry)
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return nil, cacheOperationContextError(ctx)
		}
	}
	defer func() {
		released, releaseErr := lock.ReleaseContext(context.WithoutCancel(ctx))
		if releaseErr == nil && !released {
			releaseErr = ErrCacheLockLost
		}
		resultErr = errors.Join(resultErr, releaseErr)
	}()
	renewTTL := lock.ttl
	renewal := startLockRenewal(func() (bool, error) {
		return lock.RenewContext(context.WithoutCancel(ctx), renewTTL)
	}, renewTTL)
	defer func() {
		resultErr = errors.Join(resultErr, renewal.stop())
	}()

	if err := cacheOperationContextError(ctx); err != nil {
		return nil, err
	}
	origin := uint64(0)
	if epoch != "" {
		mark, err := c.rememberFlightWatermark(ctx, key)
		if err != nil {
			return nil, err
		}
		origin, err = c.reserveRememberOrigin(ctx, key, mark)
		if err != nil {
			return nil, err
		}
	}
	if value, found, err := c.GetContext(ctx, key); err != nil || found {
		return copyRememberResult(value, err)
	}
	value, resultErr = callback()
	if resultErr != nil {
		return nil, resultErr
	}
	if err := cacheOperationContextError(ctx); err != nil {
		return value, err
	}
	private, stored, err := prepareRememberValue(value)
	if err != nil {
		return nil, err
	}
	value = private
	if renewed, renewErr := lock.RenewContext(ctx, renewTTL); renewErr != nil || !renewed {
		if renewErr != nil {
			resultErr = renewErr
		} else {
			resultErr = ErrCacheLockLost
		}
		return value, resultErr
	}
	if resultErr = c.commitRememberValue(ctx, key, stored, ttl, lock, origin); resultErr != nil {
		return nil, resultErr
	}
	return value, nil
}

// Inc 严格递增整数缓存值。
func (c *Cache) Inc(key string, step int64) (int64, error) {
	if step < 0 {
		return 0, fmt.Errorf("%w: %d", ErrInvalidCounterStep, step)
	}
	if err := validatePublicCacheKey(key); err != nil {
		return 0, err
	}
	driver, release, err := c.driver()
	if err != nil {
		return 0, err
	}
	defer release()
	c.trace("INC", key)
	return c.changeCounterWithFence(driver, key, step, false)
}

// Dec 严格递减整数缓存值。
func (c *Cache) Dec(key string, step int64) (int64, error) {
	if step < 0 {
		return 0, fmt.Errorf("%w: %d", ErrInvalidCounterStep, step)
	}
	if err := validatePublicCacheKey(key); err != nil {
		return 0, err
	}
	driver, release, err := c.driver()
	if err != nil {
		return 0, err
	}
	defer release()
	c.trace("DEC", key)
	return c.changeCounterWithFence(driver, key, step, true)
}

// Close 幂等关闭所有唯一的可关闭驱动，并拒绝后续操作。
func (c *Cache) Close() error {
	if c == nil || c.state == nil {
		return nil
	}
	c.state.closeOnce.Do(func() {
		c.state.operationMu.Lock()
		c.state.storesMu.Lock()
		c.state.closed = true
		drivers := make([]Driver, 0, len(c.state.stores))
		seen := make(map[string]bool)
		for _, driver := range c.state.stores {
			identity, identifiable := cacheDriverIdentity(driver)
			if identifiable && seen[identity] {
				continue
			}
			if identifiable {
				seen[identity] = true
			}
			drivers = append(drivers, driver)
		}
		c.state.storesMu.Unlock()
		// closed 已阻止新操作；释放生命周期锁后再执行外部 Close，避免驱动回调造成死锁。
		c.state.operationMu.Unlock()

		c.state.closeDrivers(drivers)
	})
	return c.state.closeErr
}

func (s *cacheState) closeDrivers(drivers []Driver) {
	var failures []error
	defer func() { s.closeErr = errors.Join(failures...) }()
	// 逆序登记，以原收集顺序逐个关闭；即使某个驱动退出当前协程，其他驱动仍会执行。
	for i := len(drivers) - 1; i >= 0; i-- {
		closer, ok := drivers[i].(interface{ Close() error })
		if !ok {
			continue
		}
		defer func() {
			err := cleanup.Call(closer.Close, func(panicked bool) {
				if panicked {
					failures = append(failures, errors.New("缓存驱动关闭发生 panic"))
					return
				}
				failures = append(failures, cleanup.ErrAborted)
			})
			if err != nil {
				failures = append(failures, err)
			}
		}()
	}
}

// Acquire 获取缓存锁；同一 Lock 实例不会重复获取。
func (l *Lock) Acquire() (bool, error) {
	return l.AcquireContext(context.Background())
}

// AcquireContext 获取缓存锁并在支持时把调用方上下文传递给驱动。
func (l *Lock) AcquireContext(ctx context.Context) (bool, error) {
	if ctx == nil {
		return false, ErrInvalidCacheContext
	}
	if err := cacheOperationContextError(ctx); err != nil {
		return false, err
	}
	if l == nil || l.cache == nil {
		return false, ErrInvalidCacheLock
	}
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if l.acquired {
		return false, nil
	}
	driver, release, err := l.cache.driver()
	if err != nil {
		return false, err
	}
	defer release()
	ctx, endEpoch, err := l.cache.beginEpochOperation(ctx, driver, true)
	if err != nil {
		return false, err
	}
	defer endEpoch()
	locker, ok := driver.(DistributedLocker)
	if !ok {
		return false, ErrCacheLockUnsupported
	}
	if contextual, ok := driver.(ContextualDistributedLocker); ok {
		acquired, err := contextual.AcquireLockContext(ctx, l.key, l.owner, l.ttl)
		if err == nil && acquired {
			l.acquired = true
		}
		return acquired, err
	}
	acquired, err := locker.AcquireLock(l.key, l.owner, l.ttl)
	if err == nil && acquired {
		l.acquired = true
	}
	return acquired, err
}

// Release 仅由成功获取锁的本地实例释放对应 owner。
func (l *Lock) Release() (bool, error) {
	return l.ReleaseContext(context.Background())
}

// ReleaseContext 释放缓存锁并在支持时把调用方上下文传递给驱动。
func (l *Lock) ReleaseContext(ctx context.Context) (bool, error) {
	if ctx == nil {
		return false, ErrInvalidCacheContext
	}
	if l == nil || l.cache == nil {
		return false, ErrInvalidCacheLock
	}
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if !l.acquired {
		return false, nil
	}
	driver, release, err := l.cache.driver()
	if err != nil {
		return false, err
	}
	defer release()
	ctx, endEpoch, err := l.cache.beginEpochOperation(ctx, driver, true)
	if err != nil {
		return false, err
	}
	defer endEpoch()
	locker, ok := driver.(DistributedLocker)
	if !ok {
		return false, ErrCacheLockUnsupported
	}
	if contextual, ok := driver.(ContextualDistributedLocker); ok {
		released, err := contextual.ReleaseLockContext(ctx, l.key, l.owner)
		if err == nil {
			l.acquired = false
		}
		return released, err
	}
	released, err := locker.ReleaseLock(l.key, l.owner)
	if err == nil {
		l.acquired = false
	}
	return released, err
}

// Renew 延长已获取锁的租约；驱动不支持续租时返回 ErrCacheLockUnsupported。
func (l *Lock) Renew(ttl time.Duration) (bool, error) {
	return l.RenewContext(context.Background(), ttl)
}

// RenewContext 续租缓存锁并在支持时把调用方上下文传递给驱动。
func (l *Lock) RenewContext(ctx context.Context, ttl time.Duration) (bool, error) {
	if ctx == nil {
		return false, ErrInvalidCacheContext
	}
	if l == nil || l.cache == nil {
		return false, ErrInvalidCacheLock
	}
	if ttl == 0 {
		ttl = defaultLockTTL
	}
	if ttl < 0 || ttl > maxLockTTL {
		return false, fmt.Errorf("%w: %s", ErrInvalidCacheTTL, ttl)
	}
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if !l.acquired {
		return false, nil
	}
	driver, release, err := l.cache.driver()
	if err != nil {
		return false, err
	}
	defer release()
	ctx, endEpoch, err := l.cache.beginEpochOperation(ctx, driver, true)
	if err != nil {
		return false, err
	}
	defer endEpoch()
	renewer, ok := driver.(LockRenewer)
	if !ok {
		return false, ErrCacheLockUnsupported
	}
	if contextual, ok := driver.(ContextualDistributedLocker); ok {
		renewed, err := contextual.RenewLockContext(ctx, l.key, l.owner, ttl)
		if err == nil && renewed {
			l.ttl = ttl
		}
		if err == nil && !renewed {
			l.acquired = false
		}
		return renewed, err
	}
	renewed, err := renewer.RenewLock(l.key, l.owner, ttl)
	if err == nil && renewed {
		l.ttl = ttl
	}
	if err == nil && !renewed {
		l.acquired = false
	}
	return renewed, err
}

func (c *Cache) driver() (Driver, func(), error) {
	if c == nil || c.state == nil {
		return nil, nil, ErrCacheDriverNotConfigured
	}
	c.state.operationMu.RLock()
	c.state.storesMu.RLock()
	defer c.state.storesMu.RUnlock()
	if c.state.closed {
		c.state.operationMu.RUnlock()
		return nil, nil, ErrCacheClosed
	}
	driver, exists := c.state.stores[c.storeName]
	if !exists || isNilCacheDriver(driver) {
		c.state.operationMu.RUnlock()
		return nil, nil, fmt.Errorf("%w: %s", ErrCacheDriverNotConfigured, c.storeName)
	}
	return driver, c.state.operationMu.RUnlock, nil
}

func (c *Cache) resolveTTL(values []time.Duration) (time.Duration, error) {
	if len(values) > 1 {
		return 0, fmt.Errorf("%w: 最多只能指定一个有效期", ErrInvalidCacheTTL)
	}
	if len(values) == 1 {
		if err := validateCacheTTL(values[0]); err != nil {
			return 0, err
		}
		return values[0], nil
	}
	if c == nil || c.state == nil {
		return 0, ErrCacheDriverNotConfigured
	}
	c.state.storesMu.RLock()
	ttl := c.state.storeTTLs[c.storeName]
	c.state.storesMu.RUnlock()
	return ttl, nil
}

func (c *Cache) trace(action, key string) {
	if c != nil && c.debug != nil {
		c.debug.AddCache(action, key)
	}
}

func validatePublicCacheKey(key string) error {
	if key == "" || len(key) > maxCacheKeyBytes || !utf8.ValidString(key) || hasControlCharacter(key) {
		return fmt.Errorf("%w: %q", ErrInvalidCacheKey, key)
	}
	if strings.HasPrefix(key, tagMetaPrefix) || strings.HasPrefix(key, tagReversePrefix) || strings.HasPrefix(key, cacheFencePrefix) || strings.HasPrefix(key, lockKeyPrefix) || strings.HasPrefix(key, cachekey.NamespacePrefix) {
		return fmt.Errorf("%w: %q", ErrReservedCacheKey, key)
	}
	return nil
}

func validateCacheTTL(ttl time.Duration) error {
	if ttl < 0 || ttl > MaxCacheTTL {
		return fmt.Errorf("%w: %s", ErrInvalidCacheTTL, ttl)
	}
	return nil
}

func hasControlCharacter(value string) bool {
	for _, character := range value {
		if unicode.IsControl(character) {
			return true
		}
	}
	return false
}

func newLockOwner(storeName string) (string, error) {
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	return storeName + ":" + hex.EncodeToString(random), nil
}

func isNilCacheDriver(driver Driver) bool {
	if driver == nil {
		return true
	}
	value := reflect.ValueOf(driver)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

func cacheDriverIdentity(driver Driver) (string, bool) {
	if isNilCacheDriver(driver) {
		return "", false
	}
	value := reflect.ValueOf(driver)
	if value.Kind() == reflect.Pointer {
		return fmt.Sprintf("%T:%x", driver, value.Pointer()), true
	}
	return "", false
}

func sameCacheDriver(first, second Driver) bool {
	firstIdentity, firstOK := cacheDriverIdentity(first)
	secondIdentity, secondOK := cacheDriverIdentity(second)
	return firstOK && secondOK && firstIdentity == secondIdentity
}

func cacheDriverResourceIdentity(driver Driver) (string, bool) {
	identified, ok := driver.(cacheResourceIdentified)
	if !ok {
		return "", false
	}
	identity := strings.TrimSpace(identified.CacheResourceIdentity())
	return identity, identity != ""
}
