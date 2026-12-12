package driver

import (
	"container/list"
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/cache/contract"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/cachekey"
)

const memorySweepInterval = time.Minute

const (
	cacheTagMetadataPrefix        = cachekey.TagMetadataPrefix
	cacheTagReverseMetadataPrefix = cachekey.TagReverseMetadataPrefix
	cacheFenceMetadataPrefix      = contract.FenceMetadataPrefix
)

// Memory 是支持 nil 命中、严格计数和独立锁空间的进程内缓存驱动。
type Memory struct {
	// 共享同一驱动的所有缓存实例共同保护尚未结束的读写。
	operations  atomic.Int64
	items       map[string]item
	locks       map[string]memoryLock
	order       *list.List
	maxEntries  int
	budget      *memoryBudgetPolicy
	budgetBytes uint64
	// Serializes strict snapshot allocations, including callback input and output.
	snapshotLock sync.Mutex
	// capacityEntries excludes fencing records; nextCapacityExpiry is a conservative
	// earliest deadline, reset by a sweep. Both are guarded by lock.
	capacityEntries    int
	nextCapacityExpiry time.Time
	lock               sync.RWMutex
	sequence           uint64
	lastSweep          time.Time
}

type item struct {
	value     interface{}
	expiry    time.Time
	version   uint64
	order     *list.Element
	protected bool
	bytes     uint64
}

type memoryLock struct {
	owner  string
	expiry time.Time
	bytes  uint64
}

type memoryCloneVisit struct {
	typ      reflect.Type
	kind     reflect.Kind
	pointer  uintptr
	length   int
	capacity int
}

// NewMemory 创建内存缓存驱动。
func NewMemory() *Memory {
	driver, _ := NewMemoryWithMaxEntries(0)
	return driver
}

// NewMemoryWithMaxEntries 创建带可选 FIFO 容量上限的内存缓存驱动；0 表示不限制容量。
func NewMemoryWithMaxEntries(maxEntries int) (*Memory, error) {
	if maxEntries < 0 {
		return nil, fmt.Errorf("%w: %d", ErrInvalidMemoryCapacity, maxEntries)
	}
	driver := &Memory{
		items:      make(map[string]item),
		locks:      make(map[string]memoryLock),
		maxEntries: maxEntries,
	}
	if maxEntries > 0 {
		driver.order = list.New()
	}
	return driver, nil
}

// BeginCacheEpochOperation 将操作计数覆盖到最后一次校验和可能的回滚。
func (c *Memory) BeginCacheEpochOperation(ctx context.Context, _ string, _ bool) (context.Context, func(), error) {
	c.operations.Add(1)
	return ctx, c.endCacheOperation, nil
}

func (c *Memory) endCacheOperation() { c.operations.Add(-1) }

// ActiveCacheOperations 仅供进程内缓存判定旧读写是否已经全部退出。
func (c *Memory) ActiveCacheOperations() int64 { return c.operations.Load() }

func (c *Memory) Get(key string) (interface{}, bool, error) {
	if c != nil && c.budget != nil {
		c.snapshotLock.Lock()
		defer c.snapshotLock.Unlock()
	}
	value, found, err := c.lookup(key)
	if err != nil || !found {
		return nil, false, err
	}
	if c.budget != nil {
		cloned, _, err := c.budget.snapshot(value)
		return cloned, err == nil, err
	}
	cloned, err := cloneMemoryValue(value)
	return cloned, err == nil, err
}

// lookup 借用驱动内不可变值，仅限内部使用；公开 Get 必须复制后再交给调用方。
// Has 只读取存在性，避免为丢弃的 payload 执行深拷贝。
func (c *Memory) lookup(key string) (interface{}, bool, error) {
	if c == nil {
		return nil, false, fmt.Errorf("内存缓存驱动为空")
	}
	c.lock.RLock()
	stored, found := c.items[key]
	value := stored.value
	expiry := stored.expiry
	version := stored.version
	c.lock.RUnlock()
	if !found {
		return nil, false, nil
	}
	if !expiry.IsZero() && !time.Now().Before(expiry) {
		c.lock.Lock()
		current, exists := c.items[key]
		if exists && current.version == version {
			c.removeItemLocked(key, current)
		}
		c.lock.Unlock()
		return nil, false, nil
	}
	return value, true, nil
}

func (c *Memory) Set(key string, value interface{}, ttl time.Duration) error {
	if c == nil {
		return fmt.Errorf("内存缓存驱动为空")
	}
	if err := validateDriverTTL(ttl); err != nil {
		return err
	}
	if c.budget != nil {
		c.snapshotLock.Lock()
		defer c.snapshotLock.Unlock()
	}
	now := time.Now()
	expiry := time.Time{}
	if ttl > 0 {
		expiry = now.Add(ttl)
	}
	cloned := value
	if c.budget == nil {
		var err error
		cloned, err = cloneMemoryValue(value)
		if err != nil {
			return err
		}
	}
	c.lock.Lock()
	c.ensureMapsLocked()
	c.sweepExpiredLocked(now)
	c.sequence++
	err := c.storeItemLocked(key, cloned, expiry, c.sequence, isMetadataKey(key))
	c.lock.Unlock()
	return err
}

func (c *Memory) Has(key string) (bool, error) {
	_, found, err := c.lookup(key)
	return found, err
}

func (c *Memory) Delete(key string) error {
	if c == nil {
		return fmt.Errorf("内存缓存驱动为空")
	}
	c.lock.Lock()
	if stored, exists := c.items[key]; exists {
		c.removeItemLocked(key, stored)
	}
	c.lock.Unlock()
	return nil
}

func (c *Memory) Clear() error {
	if c == nil {
		return fmt.Errorf("内存缓存驱动为空")
	}
	c.lock.Lock()
	preserved := make(map[string]item)
	for key, stored := range c.items {
		if isCapacityExemptKey(key) {
			stored.order = nil
			preserved[key] = stored
		}
	}
	c.items = preserved
	if c.budget != nil {
		c.budgetBytes = 0
		for _, stored := range c.items {
			c.budgetBytes += stored.bytes
		}
		for _, lease := range c.locks {
			c.budgetBytes += lease.bytes
		}
	}
	c.capacityEntries = 0
	c.nextCapacityExpiry = time.Time{}
	if c.maxEntries > 0 {
		c.order = list.New()
		for key, stored := range c.items {
			stored.order = c.order.PushBack(key)
			c.items[key] = stored
		}
	} else {
		c.order = nil
	}
	c.lock.Unlock()
	return nil
}

func (c *Memory) Inc(key string, step int64) (int64, error) {
	if c == nil {
		return 0, fmt.Errorf("内存缓存驱动为空")
	}
	if err := validateCounterStep(step); err != nil {
		return 0, err
	}
	if c.budget != nil {
		c.snapshotLock.Lock()
		defer c.snapshotLock.Unlock()
	}
	now := time.Now()
	c.lock.Lock()
	defer c.lock.Unlock()
	c.ensureMapsLocked()
	c.sweepExpiredLocked(now)

	stored, found := c.items[key]
	if found && !stored.expiry.IsZero() && !now.Before(stored.expiry) {
		c.removeItemLocked(key, stored)
		stored = item{}
		found = false
	}
	current := int64(0)
	if found {
		var err error
		current, err = strictCounterValue(stored.value)
		if err != nil {
			return 0, err
		}
	}
	updated, err := checkedCounterAdd(current, step)
	if err != nil {
		return 0, err
	}
	c.sequence++
	if err = c.storeItemLocked(key, updated, stored.expiry, c.sequence, isMetadataKey(key)); err != nil {
		return 0, err
	}
	return updated, nil
}

func (c *Memory) Dec(key string, step int64) (int64, error) {
	if c == nil {
		return 0, fmt.Errorf("内存缓存驱动为空")
	}
	if err := validateCounterStep(step); err != nil {
		return 0, err
	}
	if c.budget != nil {
		c.snapshotLock.Lock()
		defer c.snapshotLock.Unlock()
	}
	now := time.Now()
	c.lock.Lock()
	defer c.lock.Unlock()
	c.ensureMapsLocked()
	c.sweepExpiredLocked(now)

	stored, found := c.items[key]
	if found && !stored.expiry.IsZero() && !now.Before(stored.expiry) {
		c.removeItemLocked(key, stored)
		stored = item{}
		found = false
	}
	current := int64(0)
	if found {
		var err error
		current, err = strictCounterValue(stored.value)
		if err != nil {
			return 0, err
		}
	}
	updated, err := checkedCounterSubtract(current, step)
	if err != nil {
		return 0, err
	}
	c.sequence++
	if err = c.storeItemLocked(key, updated, stored.expiry, c.sequence, isMetadataKey(key)); err != nil {
		return 0, err
	}
	return updated, nil
}

// AcquireLock 获取进程内锁，过期锁会在同一临界区内被替换。
func (c *Memory) AcquireLock(key string, owner string, ttl time.Duration) (bool, error) {
	if c == nil || owner == "" || ttl <= 0 {
		return false, ErrInvalidCacheLock
	}
	now := time.Now()
	c.lock.Lock()
	defer c.lock.Unlock()
	c.ensureMapsLocked()
	c.sweepExpiredLocked(now)
	if c.budget != nil {
		c.sweepBudgetExpiredLocked(now)
	}
	if existing, found := c.locks[key]; found && existing.expiry.After(now) {
		return false, nil
	}
	charge := uint64(0)
	if c.budget != nil {
		available := c.budget.MaxBytes - c.budgetBytes
		if len(c.locks) >= c.budget.MaxLocks || memoryLockCharge > available || uint64(len(key)) > available-memoryLockCharge || uint64(len(owner)) > available-memoryLockCharge-uint64(len(key)) {
			return false, ErrMemoryCapacityExhausted
		}
		charge = memoryLockCharge + uint64(len(key)) + uint64(len(owner))
		key, owner = strings.Clone(key), strings.Clone(owner)
		c.budgetBytes += charge
	}
	c.locks[key] = memoryLock{owner: owner, expiry: now.Add(ttl), bytes: charge}
	return true, nil
}

// ReleaseLock 仅允许未过期锁的 owner 释放锁。
func (c *Memory) ReleaseLock(key string, owner string) (bool, error) {
	if c == nil || owner == "" {
		return false, ErrInvalidCacheLock
	}
	now := time.Now()
	c.lock.Lock()
	defer c.lock.Unlock()
	existing, found := c.locks[key]
	if !found {
		return false, nil
	}
	if !existing.expiry.After(now) {
		c.removeLockLocked(key, existing)
		return false, nil
	}
	if existing.owner != owner {
		return false, nil
	}
	c.removeLockLocked(key, existing)
	return true, nil
}

// RenewLock 仅允许当前 owner 延长未过期的内存锁租约。
func (c *Memory) RenewLock(key string, owner string, ttl time.Duration) (bool, error) {
	if c == nil || owner == "" || ttl <= 0 {
		return false, ErrInvalidCacheLock
	}
	now := time.Now()
	c.lock.Lock()
	defer c.lock.Unlock()
	existing, found := c.locks[key]
	if !found || !existing.expiry.After(now) {
		if found {
			c.removeLockLocked(key, existing)
		}
		return false, nil
	}
	if existing.owner != owner {
		return false, nil
	}
	existing.expiry = now.Add(ttl)
	if c.budget != nil {
		key = strings.Clone(key)
	}
	c.locks[key] = existing
	return true, nil
}

// cloneMemoryValue 复制常见可变值，避免缓存内部状态被调用方通过 map、slice 或指针旁路修改。
func cloneMemoryValue(value interface{}) (cloned interface{}, cloneErr error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			cloned = nil
			cloneErr = fmt.Errorf("%w: %v", ErrUnsupportedMemoryValue, recovered)
		}
	}()
	if value == nil {
		return nil, nil
	}
	switch value.(type) {
	case bool, string,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64, uintptr,
		float32, float64, complex64, complex128, time.Time:
		return value, nil
	}
	result := cloneMemoryReflect(reflect.ValueOf(value), make(map[memoryCloneVisit]reflect.Value), &cloneErr)
	if cloneErr != nil {
		return nil, cloneErr
	}
	if !result.IsValid() {
		return nil, nil
	}
	return result.Interface(), nil
}

func cloneMemoryReflect(value reflect.Value, visited map[memoryCloneVisit]reflect.Value, cloneErr *error) reflect.Value {
	if !value.IsValid() || *cloneErr != nil {
		return value
	}
	switch value.Kind() {
	case reflect.Interface:
		if value.IsNil() {
			return reflect.Zero(value.Type())
		}
		cloned := cloneMemoryReflect(value.Elem(), visited, cloneErr)
		result := reflect.New(value.Type()).Elem()
		if cloned.IsValid() && cloned.Type().AssignableTo(value.Type()) {
			result.Set(cloned)
		}
		return result
	case reflect.Pointer:
		if value.IsNil() {
			return reflect.Zero(value.Type())
		}
		visit := memoryCloneVisit{typ: value.Type(), kind: value.Kind(), pointer: value.Pointer()}
		if cloned, exists := visited[visit]; exists {
			return cloned
		}
		result := reflect.New(value.Type().Elem())
		if result.Type() != value.Type() {
			result = result.Convert(value.Type())
		}
		visited[visit] = result
		result.Elem().Set(cloneMemoryReflect(value.Elem(), visited, cloneErr))
		return result
	case reflect.Map:
		if value.IsNil() {
			return reflect.Zero(value.Type())
		}
		visit := memoryCloneVisit{typ: value.Type(), kind: value.Kind(), pointer: value.Pointer()}
		if cloned, exists := visited[visit]; exists {
			return cloned
		}
		result := reflect.MakeMapWithSize(value.Type(), value.Len())
		visited[visit] = result
		iter := value.MapRange()
		for iter.Next() {
			if !memorySnapshotImmutableKey(iter.Key()) {
				*cloneErr = fmt.Errorf("%w: map 键包含可变引用", ErrUnsupportedMemoryValue)
				return reflect.Zero(value.Type())
			}
			result.SetMapIndex(iter.Key(), cloneMemoryReflect(iter.Value(), visited, cloneErr))
		}
		return result
	case reflect.Slice:
		if value.IsNil() {
			return reflect.Zero(value.Type())
		}
		visit := memoryCloneVisit{
			typ:      value.Type(),
			kind:     value.Kind(),
			pointer:  value.Pointer(),
			length:   value.Len(),
			capacity: value.Cap(),
		}
		if cloned, exists := visited[visit]; exists {
			return cloned
		}
		result := reflect.MakeSlice(value.Type(), value.Len(), value.Len())
		visited[visit] = result
		// 标量元素不包含可变引用（字符串底层数据不可变）；批量复制保留命名类型与隔离。
		// 含 map、slice、指针或结构体的元素仍走递归，不能把浅复制当作深快照。
		switch value.Type().Elem().Kind() {
		case reflect.Bool, reflect.String,
			reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
			reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
			reflect.Copy(result, value)
			return result
		}
		for index := 0; index < value.Len(); index++ {
			result.Index(index).Set(cloneMemoryReflect(value.Index(index), visited, cloneErr))
		}
		return result
	case reflect.Array:
		result := reflect.New(value.Type()).Elem()
		for index := 0; index < value.Len(); index++ {
			result.Index(index).Set(cloneMemoryReflect(value.Index(index), visited, cloneErr))
		}
		return result
	case reflect.Struct:
		if value.Type() == reflect.TypeFor[time.Time]() {
			return value
		}
		result := reflect.New(value.Type()).Elem()
		result.Set(value)
		for index := 0; index < value.NumField(); index++ {
			if !result.Field(index).CanSet() {
				if !memorySnapshotImmutableType(value.Field(index).Type()) {
					*cloneErr = fmt.Errorf("%w: %s.%s 为私有可变字段", ErrUnsupportedMemoryValue, value.Type(), value.Type().Field(index).Name)
					return reflect.Zero(value.Type())
				}
				continue
			}
			result.Field(index).Set(cloneMemoryReflect(value.Field(index), visited, cloneErr))
		}
		return result
	case reflect.Chan, reflect.Func, reflect.UnsafePointer:
		*cloneErr = fmt.Errorf("%w: %s", ErrUnsupportedMemoryValue, value.Type())
		return reflect.Zero(value.Type())
	default:
		return value
	}
}

func (c *Memory) ensureMapsLocked() {
	if c.items == nil {
		c.items = make(map[string]item)
	}
	if c.locks == nil {
		c.locks = make(map[string]memoryLock)
	}
	if c.maxEntries > 0 && c.order == nil {
		c.order = list.New()
		for key, stored := range c.items {
			stored.order = c.order.PushBack(key)
			c.items[key] = stored
		}
	}
}

// storeItemLocked 写入缓存项并按 FIFO 顺序淘汰最早的业务项；调用方必须持有写锁。
func (c *Memory) storeItemLocked(key string, value interface{}, expiry time.Time, version uint64, protected bool) error {
	if c.budget != nil {
		return c.storeBudgetItemLocked(key, value, expiry, version, protected)
	}
	if stored, exists := c.items[key]; exists {
		stored.value = value
		stored.expiry = expiry
		stored.version = version
		stored.protected = stored.protected || protected
		c.items[key] = stored
		c.noteCapacityExpiryLocked(key, expiry)
		return nil
	}
	if c.maxEntries <= 0 {
		c.items[key] = item{value: value, expiry: expiry, version: version, protected: protected}
		if !isCapacityExemptKey(key) {
			c.capacityEntries++
			c.noteCapacityExpiryLocked(key, expiry)
		}
		return nil
	}
	if isCapacityExemptKey(key) {
		stored := item{value: value, expiry: expiry, version: version, protected: true}
		stored.order = c.order.PushBack(key)
		c.items[key] = stored
		return nil
	}
	// Reclaim due entries before rejecting a protected write or evicting live data.
	// A stale early hint can trigger one extra sweep, never delay reclamation.
	if c.capacityUsedLocked() >= c.maxEntries && !c.nextCapacityExpiry.IsZero() {
		if now := time.Now(); !now.Before(c.nextCapacityExpiry) {
			c.sweepExpiredItemsLocked(now)
		}
	}
	if protected {
		if c.capacityUsedLocked() >= c.maxEntries {
			return ErrMemoryCapacityExhausted
		}
	} else {
		for c.capacityUsedLocked() >= c.maxEntries {
			oldestKey, oldestItem, found := c.oldestEvictableItemLocked()
			if !found {
				return ErrMemoryCapacityExhausted
			}
			c.removeItemLocked(oldestKey, oldestItem)
		}
	}
	stored := item{value: value, expiry: expiry, version: version, protected: protected}
	stored.order = c.order.PushBack(key)
	c.items[key] = stored
	c.capacityEntries++
	c.noteCapacityExpiryLocked(key, expiry)
	return nil
}

func (c *Memory) capacityUsedLocked() int {
	return c.capacityEntries
}

func (c *Memory) noteCapacityExpiryLocked(key string, expiry time.Time) {
	if isCapacityExemptKey(key) || expiry.IsZero() {
		return
	}
	if c.nextCapacityExpiry.IsZero() || expiry.Before(c.nextCapacityExpiry) {
		c.nextCapacityExpiry = expiry
	}
}

func (c *Memory) oldestEvictableItemLocked() (string, item, bool) {
	for element := c.order.Front(); element != nil; element = element.Next() {
		key, ok := element.Value.(string)
		if !ok {
			continue
		}
		stored, exists := c.items[key]
		if exists && !stored.protected {
			return key, stored, true
		}
	}
	return "", item{}, false
}

func isMetadataKey(key string) bool {
	return cachekey.IsTagMetadata(key) || strings.HasPrefix(key, cacheFenceMetadataPrefix)
}

func isCapacityExemptKey(key string) bool {
	return strings.HasPrefix(key, cacheFenceMetadataPrefix)
}

// removeItemLocked 删除缓存项及其 FIFO 索引；调用方必须持有写锁。
func (c *Memory) removeItemLocked(key string, stored item) {
	if stored.order != nil && c.order != nil {
		c.order.Remove(stored.order)
	}
	delete(c.items, key)
	if c.budget != nil {
		c.budgetBytes -= stored.bytes
	}
	if !isCapacityExemptKey(key) {
		c.capacityEntries--
	}
}

// sweepExpiredItemsLocked also rebuilds the conservative capacity deadline.
// It does not reset the lock sweep clock: capacity pressure is not a lock sweep.
func (c *Memory) sweepExpiredItemsLocked(now time.Time) {
	c.nextCapacityExpiry = time.Time{}
	for key, stored := range c.items {
		if !stored.expiry.IsZero() && !now.Before(stored.expiry) {
			c.removeItemLocked(key, stored)
		} else {
			c.noteCapacityExpiryLocked(key, stored.expiry)
		}
	}
}

func (c *Memory) sweepExpiredLocked(now time.Time) {
	if !c.lastSweep.IsZero() && now.Sub(c.lastSweep) < memorySweepInterval {
		return
	}
	c.sweepExpiredItemsLocked(now)
	for key, lock := range c.locks {
		if !lock.expiry.After(now) {
			c.removeLockLocked(key, lock)
		}
	}
	c.lastSweep = now
}

func (c *Memory) removeLockLocked(key string, lease memoryLock) {
	delete(c.locks, key)
	if c.budget != nil {
		c.budgetBytes -= lease.bytes
	}
}
