//go:build cgo

package database

import (
	"errors"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/cache"
	"github.com/zhuhanxin0308/thinkgo/v3/db"
)

// 已编码的整数与旧裸 JSON 都参与精确 CAS；比较仍使用读取到的完整原始字节。
func TestSQLitePreciseCounterValues(t *testing.T) {
	_, store, _ := newGenerationInterleavingDrivers(t, "")
	const initial int64 = 1<<53 + 1
	for _, legacy := range []bool{false, true} {
		key := strconv.FormatBool(legacy)
		if err := store.Set(key, initial, 0); err != nil {
			t.Fatal(err)
		}
		if legacy {
			_, err := db.NewDB(store.conn).Table(store.table).Where("key", mustStorageKey(t, store, key)).Update(map[string]interface{}{
				"value": " \n" + strconv.FormatInt(initial, 10) + "\t",
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		if value, err := store.Inc(key, 1); err != nil || value != initial+1 {
			t.Fatalf("精确递增失败：旧格式=%t，值=%d，错误=%v", legacy, value, err)
		}
		if value, err := store.Dec(key, 1); err != nil || value != initial {
			t.Fatalf("精确递减失败：旧格式=%t，值=%d，错误=%v", legacy, value, err)
		}
		if value, found, err := store.Get(key); err != nil || !found || value != initial {
			t.Fatalf("计数器读取改变类型或精度：%#v (%T)，%t，%v", value, value, found, err)
		}
	}
	if err := store.Set("maximum", int64(math.MaxInt64), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Inc("maximum", 1); !errors.Is(err, ErrCounterOverflow) {
		t.Fatalf("精确整数溢出未被拒绝：%v", err)
	}
	if value, found, err := store.Get("maximum"); err != nil || !found || value != int64(math.MaxInt64) {
		t.Fatalf("失败的递增损坏原值：%#v，%t，%v", value, found, err)
	}
}

// 普通写入、批量读取及租约事务使用相同编码，同时保留租约所有权。
func TestSQLitePreciseValueLeaseAndBatch(t *testing.T) {
	_, store, _ := newGenerationInterleavingDrivers(t, "")
	manager := cache.NewCache(nil, store)
	const key, lock, owner = "value", "lease", "owner"
	if err := manager.SetMany(map[string]interface{}{key: int64(math.MinInt64)}, 0); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.AcquireLock(lock, owner, time.Minute); err != nil || !ok {
		t.Fatalf("无法取得租约：%t，%v", ok, err)
	}
	ok, err := store.UpdateIfLockOwnerContext(t.Context(), key, 0, lock, owner, func(value interface{}, found bool) (interface{}, bool, error) {
		if !found || value != int64(math.MinInt64) {
			return nil, false, errors.New("租约回调未取得精确 int64")
		}
		return uint64(math.MaxUint64), false, nil
	})
	if err != nil || !ok {
		t.Fatalf("租约更新失败：%t，%v", ok, err)
	}
	if values, err := manager.GetMany([]string{key}); err != nil || values[key] != uint64(math.MaxUint64) {
		t.Fatalf("批量读取丢失 uint64：%v，%v", values, err)
	}
	if ok, err := store.ReleaseLock(lock, owner); err != nil || !ok {
		t.Fatalf("数据编码破坏了租约 owner：%t，%v", ok, err)
	}
}
