package cache

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	cacheDriver "github.com/zhuhanxin0308/thinkgo/v3/cache/driver"
)

type rememberSnapshotMap map[string][]byte

// 模拟允许直接保留、返回业务引用的定制驱动，其他内部元数据仍由真实内存驱动处理。
type rememberReferenceDriver struct {
	Driver
	mu     sync.Mutex
	value  interface{}
	found  bool
	misses int
	writes int
}

type rememberLockedReferenceDriver struct {
	*rememberReferenceDriver
	DistributedLocker
	LockRenewer
	LockGuardedUpdater
}

func (driver *rememberReferenceDriver) Get(key string) (interface{}, bool, error) {
	if key != "shared" {
		return driver.Driver.Get(key)
	}
	driver.mu.Lock()
	defer driver.mu.Unlock()
	if driver.misses > 0 {
		driver.misses--
		return nil, false, nil
	}
	return driver.value, driver.found, nil
}

func (driver *rememberReferenceDriver) Set(key string, value interface{}, ttl time.Duration) error {
	if key != "shared" {
		return driver.Driver.Set(key, value, ttl)
	}
	driver.mu.Lock()
	defer driver.mu.Unlock()
	driver.value, driver.found = value, true
	driver.writes++
	return nil
}

func newRememberSnapshotSource() rememberSnapshotMap {
	shared := []byte("loaded")
	return rememberSnapshotMap{"first": shared, "alias": shared}
}

// 一次回调服务两个别名调用；每个结果保留内部别名，却与其他调用、原对象及存储分离。
func TestRememberSnapshotSeparatesCoalescedResults(t *testing.T) {
	for _, direct := range []bool{false, true} {
		t.Run(map[bool]string{false: "内存驱动", true: "引用驱动"}[direct], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				memory := cacheDriver.NewMemory()
				var backend Driver = memory
				if direct {
					backend = &rememberReferenceDriver{Driver: memory}
				}
				owner, alias := newIssue148Aliases(t, backend)
				source := newRememberSnapshotSource()
				entered, release := make(chan struct{}), make(chan struct{})
				calls := 0
				first := startRemember(t.Context(), owner, func() (interface{}, error) {
					calls++
					close(entered)
					<-release
					return source, nil
				})
				<-entered
				second := startRemember(t.Context(), alias, func() (interface{}, error) {
					calls++
					return nil, errors.New("等待者重复执行了回调")
				})
				synctest.Wait()
				close(release)
				one, two := <-first, <-second
				if one.err != nil || two.err != nil || calls != 1 {
					t.Fatalf("合并结果错误：%v，%v，回调次数 %d", one.err, two.err, calls)
				}
				left, leftOK := one.value.(rememberSnapshotMap)
				right, rightOK := two.value.(rememberSnapshotMap)
				if !leftOK || !rightOK {
					t.Fatalf("回调具体类型丢失：%T，%T", one.value, two.value)
				}
				stored, found, err := owner.Get("shared")
				if err != nil || !found {
					t.Fatalf("回调结果没有写入：%t，%v", found, err)
				}
				cached := stored.(rememberSnapshotMap)
				left["first"][0] = '1'
				if left["alias"][0] != '1' || right["first"][0] != 'l' || source["first"][0] != 'l' || cached["first"][0] != 'l' {
					t.Fatal("首个返回值污染了其他所有者，或丢失自身共享引用")
				}
				right["first"][0] = '2'
				source["first"][0] = '3'
				cached["first"][0] = '4'
				if left["first"][0] != '1' || right["first"][0] != '2' || source["first"][0] != '3' || cached["first"][0] != '4' {
					t.Fatal("返回值、回调原对象与驱动存储仍共享可变内容")
				}
			})
		})
	}
}

// 初次命中和共享加载中的二次命中都不能把定制驱动持有的引用交给调用者。
func TestRememberSnapshotCopiesCacheHits(t *testing.T) {
	for _, locked := range []bool{false, true} {
		for _, misses := range []int{0, 1} {
			for _, unsafe := range []bool{false, true} {
				memory := cacheDriver.NewMemory()
				source := newRememberSnapshotSource()
				backend := &rememberReferenceDriver{Driver: memory, value: source, found: true, misses: misses}
				if unsafe {
					backend.value = rememberPrivateValue{values: []int{1}}
				}
				var driver Driver = backend
				if locked {
					driver = &rememberLockedReferenceDriver{backend, memory, memory, memory}
				}
				manager := NewCache(nil, driver)
				load := func() (interface{}, error) {
					t.Error("命中缓存时执行了加载回调")
					return nil, nil
				}
				var value interface{}
				var err error
				if locked {
					value, err = manager.RememberWithLock("shared", time.Minute, time.Minute, load)
				} else {
					value, err = manager.Remember("shared", time.Minute, load)
				}
				if unsafe {
					if !errors.Is(err, ErrInvalidCacheValue) || value != nil {
						t.Errorf("已存储的不安全值没有被拒绝：带锁 %t，未命中次数 %d，%T，%v", locked, misses, value, err)
					}
				} else if err != nil {
					t.Fatal(err)
				} else {
					value.(rememberSnapshotMap)["first"][0] = 'x'
				}
				if source["first"][0] != 'l' || backend.writes != 0 {
					t.Errorf("带锁 %t，第 %d 次读取后，命中结果污染了源值或产生写回", locked, misses+1)
				}
			}
		}
	}
}

type rememberPrivateValue struct{ values []int }

type rememberScalarResource int

func (rememberScalarResource) Close() error { return nil }

// 统一拒绝无法安全隔离的值；即使后端本来接受该值，也不能先写入再报错。
func TestRememberSnapshotRejectsUnsafeValuesBeforeWrite(t *testing.T) {
	cycle := map[string]interface{}{}
	cycle["self"] = cycle
	backing := []int{1, 2, 3}
	for _, test := range []struct {
		name  string
		value interface{}
	}{
		{"循环引用", cycle},
		{"重叠切片", [][]int{backing[:2], backing[1:]}},
		{"私有可变字段", rememberPrivateValue{values: []int{1}}},
		{"锁状态", &sync.Mutex{}},
		{"命名资源句柄", rememberScalarResource(1)},
		{"私有资源字段", struct{ handle rememberScalarResource }{1}},
		{"资源映射键", map[rememberScalarResource]string{1: "item"}},
		{"通道", make(chan int)},
		{"函数", func() {}},
	} {
		t.Run(test.name, func(t *testing.T) {
			memory := cacheDriver.NewMemory()
			backend := &rememberReferenceDriver{Driver: memory}
			manager := NewCache(nil, backend)
			value, err := manager.Remember("shared", time.Minute, func() (interface{}, error) { return test.value, nil })
			if !errors.Is(err, ErrInvalidCacheValue) || value != nil || backend.writes != 0 {
				t.Fatalf("不安全值未在写入前失败：返回 %T，错误 %v，写入次数 %d", value, err, backend.writes)
			}
			if value, err := manager.Remember("shared", time.Minute, func() (interface{}, error) { return "retry", nil }); err != nil || value != "retry" {
				t.Fatalf("快照失败后无法重新加载：%v，%v", value, err)
			}
		})
	}
}

// 支持的 Go 值保持命名类型、typed nil、时间与安全私有标量字段，避免借 JSON 转换改变业务类型。
func TestRememberSnapshotPreservesSupportedTypes(t *testing.T) {
	type privateScalar struct{ name string }
	for _, input := range []interface{}{
		nil, (*int)(nil), rememberSnapshotMap(nil), []byte(nil),
		newRememberSnapshotSource(), privateScalar{name: "stable"}, time.Date(2026, time.December, 2, 12, 0, 0, 0, time.FixedZone("business", 8*60*60)),
	} {
		manager := NewCache(nil, cacheDriver.NewMemory())
		for _, loading := range []bool{true, false} {
			value, err := manager.Remember("shared", time.Minute, func() (interface{}, error) {
				if !loading {
					t.Error("已缓存的 typed nil 被当作未命中")
				}
				return input, nil
			})
			if err != nil || reflect.TypeOf(value) != reflect.TypeOf(input) || !reflect.DeepEqual(value, input) {
				t.Errorf("类型或值不一致：%T/%T，错误 %v", value, input, err)
			}
		}
	}
}

type rememberEncodingValue struct{ Bytes []byte }

// 业务序列化器允许修改其接收者，框架必须让它只接触独立的存储副本。
func (value *rememberEncodingValue) MarshalJSON() ([]byte, error) {
	value.Bytes[0] = 's'
	return json.Marshal(string(value.Bytes))
}

func TestRememberSnapshotSeparatesSerializationInput(t *testing.T) {
	for _, locked := range []bool{false, true} {
		t.Run(map[bool]string{false: "Remember", true: "RememberWithLock"}[locked], func(t *testing.T) {
			backend, err := cacheDriver.NewFile(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			manager := NewCache(nil, backend)
			t.Cleanup(func() { _ = manager.Close() })
			source := &rememberEncodingValue{Bytes: []byte("loaded")}
			load := func() (interface{}, error) { return source, nil }
			var result interface{}
			if locked {
				result, err = manager.RememberWithLock("shared", time.Minute, time.Minute, load)
			} else {
				result, err = manager.Remember("shared", time.Minute, load)
			}
			if err != nil {
				t.Fatal(err)
			}
			value, ok := result.(*rememberEncodingValue)
			if !ok || string(value.Bytes) != "loaded" || string(source.Bytes) != "loaded" {
				t.Fatalf("序列化过程污染回调或返回值：%T，原值 %q", result, source.Bytes)
			}
			value.Bytes[0] = 'r'
			if string(source.Bytes) != "loaded" {
				t.Fatal("加载者的返回值仍与回调原对象共享引用")
			}
			stored, found, err := manager.Get("shared")
			if err != nil || !found || stored != "soaded" {
				t.Fatalf("隔离序列化器后存储语义发生变化：%v，%t，%v", stored, found, err)
			}
		})
	}
}

func TestRememberWithLockSnapshotRejectsUnsafeValue(t *testing.T) {
	manager := NewCache(nil, cacheDriver.NewMemory())
	cycle := map[string]interface{}{}
	cycle["self"] = cycle
	value, err := manager.RememberWithLockContext(context.Background(), "shared", time.Minute, time.Minute, func() (interface{}, error) { return cycle, nil })
	if !errors.Is(err, ErrInvalidCacheValue) || value != nil {
		t.Fatalf("带锁加载没有拒绝不安全值：%T，%v", value, err)
	}
	if _, found, err := manager.Get("shared"); err != nil || found {
		t.Fatalf("带锁加载在快照校验前写入：%t，%v", found, err)
	}
	if value, err := manager.RememberWithLock("shared", time.Minute, time.Minute, func() (interface{}, error) { return "retry", nil }); err != nil || value != "retry" {
		t.Fatalf("快照失败后没有释放租约：%v，%v", value, err)
	}
}

// 不可复制的加载结果向合并调用统一报错，并释放加载组以允许下一次重试。
func TestRememberSnapshotRejectsSharedUnsafeResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := &rememberReferenceDriver{Driver: cacheDriver.NewMemory()}
		owner, alias := newIssue148Aliases(t, backend)
		entered, release := make(chan struct{}), make(chan struct{})
		first := startRemember(t.Context(), owner, func() (interface{}, error) {
			close(entered)
			<-release
			return &sync.Mutex{}, nil
		})
		<-entered
		second := startRemember(t.Context(), alias, func() (interface{}, error) {
			t.Error("同一加载组重复执行回调")
			return nil, nil
		})
		synctest.Wait()
		close(release)
		for _, result := range []issue148RememberResult{<-first, <-second} {
			if result.value != nil || !errors.Is(result.err, ErrInvalidCacheValue) {
				t.Errorf("等待者没有取得统一快照错误：%T，%v", result.value, result.err)
			}
		}
		if backend.writes != 0 {
			t.Fatal("不安全的共享结果进入了驱动")
		}
		if value, err := alias.Remember("shared", time.Minute, func() (interface{}, error) { return "retry", nil }); err != nil || value != "retry" {
			t.Fatalf("失败的共享加载组未释放：%v，%v", value, err)
		}
	})
}
