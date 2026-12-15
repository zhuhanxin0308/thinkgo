package cache

import (
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	cacheDriver "github.com/zhuhanxin0308/thinkgo/v3/cache/driver"
	cacheDatabase "github.com/zhuhanxin0308/thinkgo/v3/cache/driver/database"
	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
)

// TestCacheJSONIntegerRoundTrip 验证内存与 JSON 持久化后端对显式 json.Number 使用相同精度合同。
func TestCacheJSONIntegerRoundTrip(t *testing.T) {
	backends := map[string]func(*testing.T) Driver{
		"memory": func(*testing.T) Driver { return cacheDriver.NewMemory() },
		"file": func(t *testing.T) Driver {
			backend, err := cacheDriver.NewFile(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			return backend
		},
		"redis":    atomicOrderRedis,
		"database": preciseIntegerDatabase,
	}
	for name, backend := range backends {
		t.Run(name, func(t *testing.T) {
			manager := NewCache(nil, backend(t))
			for _, value := range []interface{}{
				int64(math.MaxInt64), int64(math.MinInt64), uint64(math.MaxUint64), int64(42), uint64(42),
				json.Number("9223372036854775807"), json.Number("9223372036854775808"),
				json.Number("18446744073709551615"), json.Number("-9223372036854775809"),
				json.Number("123456789012345678901234567890"),
			} {
				if err := manager.Set("number", value); err != nil {
					t.Fatal(err)
				}
				got, found, err := manager.Get("number")
				if err != nil || !found || got != value {
					t.Errorf("整数往返失真: input=%#v (%T) got=%#v (%T) found=%v err=%v", value, value, got, got, found, err)
				}
			}
			for _, invalid := range []json.Number{"", "invalid", "01", "+1", "NaN", "1e"} {
				if err := manager.Set("invalid", invalid); !errors.Is(err, ErrInvalidCacheValue) {
					t.Errorf("非法数字未在写入时拒绝: %q", invalid)
				}
			}
			if err := manager.Set("decimal", json.Number("1.5")); err != nil {
				t.Fatal(err)
			}
			decimal, found, err := manager.Get("decimal")
			var expectedDecimal interface{} = 1.5
			if name == "memory" || name == "database" {
				expectedDecimal = json.Number("1.5")
			}
			if err != nil || !found || decimal != expectedDecimal {
				t.Fatalf("既有小数类型改变: value=%#v err=%v", decimal, err)
			}
			if err := manager.Set("nil", nil); err != nil {
				t.Fatal(err)
			}
			if value, found, err := manager.Get("nil"); err != nil || !found || value != nil {
				t.Fatalf("nil 命中语义改变: value=%v found=%v err=%v", value, found, err)
			}
			if err := manager.SetMany(map[string]interface{}{"first": "valid", "last": json.Number("bad")}); !errors.Is(err, ErrInvalidCacheValue) {
				t.Fatalf("批量非法数字未在提交前拒绝: %v", err)
			}
			if _, found, err := manager.Get("first"); err != nil || found {
				t.Fatalf("可预见编码失败仍提交了批量前缀: found=%v err=%v", found, err)
			}
		})
	}
}

// 数据库后端通过真实 SQLite 参加同一组公开合同测试，未启用 CGO 时明确跳过。
func preciseIntegerDatabase(t *testing.T) Driver {
	t.Helper()
	pool, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	pool.SetMaxOpenConns(1)
	if err := pool.Ping(); err != nil {
		if strings.Contains(err.Error(), "CGO_ENABLED=0") || strings.Contains(err.Error(), "requires cgo") {
			t.Skipf("真实数据库缓存需要 CGO：%v", err)
		}
		t.Fatal(err)
	}
	store, err := cacheDatabase.NewDB(db.NewSQLConnection(pool, &builder.Sqlite{}), "precise_values")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureTable(); err != nil {
		t.Fatal(err)
	}
	return store
}

// TestCacheWideIntegerEnvelopeRejectsCorruption 验证扩展编码不接受非法文本或非整数。
func TestCacheWideIntegerEnvelopeRejectsCorruption(t *testing.T) {
	for _, text := range []string{"", "01", "+1", "1.5", "1e3", "null"} {
		if _, err := decodePreciseCacheInteger(text, cacheIntegerEncoding+"json-number-wide"); !errors.Is(err, ErrCorruptCacheEnvelope) {
			t.Fatalf("扩展整数信封接受损坏值 %q: %v", text, err)
		}
	}
}

// 计数须以输入浮点数的精确整数值为准，不能使用仅可还原到原位宽的最短十进制串。
func TestCacheExactNumericCounters(t *testing.T) {
	file, err := cacheDriver.NewFile(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, backend := range map[string]Driver{"memory": cacheDriver.NewMemory(), "file": file, "redis": atomicOrderRedis(t)} {
		t.Run(name, func(t *testing.T) {
			manager := NewCache(nil, backend)
			for _, tc := range []struct {
				value interface{}
				want  int64
			}{
				{float32(1 << 30), 1 << 30},
				{float32(-1 << 30), -1 << 30},
				{float64(1 << 60), 1 << 60},
			} {
				if err := manager.Set("counter", tc.value); err != nil {
					t.Fatal(err)
				}
				if got, err := manager.Inc("counter", 1); err != nil || got != tc.want+1 {
					t.Errorf("%T(%d) 递增后为 %d，错误=%v", tc.value, tc.want, got, err)
				}
				if got, err := manager.Dec("counter", 2); err != nil || got != tc.want-1 {
					t.Errorf("%T(%d) 递减后为 %d，错误=%v", tc.value, tc.want, got, err)
				}
			}
			for _, n := range []json.Number{"1.0000000000000001", "1.0", "1e3", "1e-400", "1e400"} {
				t.Run(n.String(), func(t *testing.T) {
					if err := manager.Set("number", n); err != nil {
						t.Fatal(err)
					}
					if _, err := manager.Inc("number", 1); !errors.Is(err, cacheDriver.ErrInvalidCounterValue) {
						t.Errorf("递增未拒绝 %s，错误=%v", n, err)
					}
					if _, err := manager.Dec("number", 1); !errors.Is(err, cacheDriver.ErrInvalidCounterValue) {
						t.Errorf("递减未拒绝 %s，错误=%v", n, err)
					}
					if got, found, err := manager.Get("number"); err != nil || !found || got != n {
						t.Errorf("计数失败后原值 %s 变为 %#v，命中=%t，错误=%v", n, got, found, err)
					}
					if err := manager.Forget("number"); err != nil {
						t.Fatal(err)
					}
					if _, found, err := manager.Get("number"); err != nil || found {
						t.Fatalf("删除后命中=%t，错误=%v", found, err)
					}
				})
			}
		})
	}
}

// 只更新名称时，对象和数组中的整数必须按原值写回，包括可用浮点精确表示的大整数。
func TestCacheUpdatePreservesNestedIntegers(t *testing.T) {
	file, err := cacheDriver.NewFile(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, backend := range map[string]Driver{"file": file, "redis": atomicOrderRedis(t)} {
		t.Run(name, func(t *testing.T) {
			manager := NewCache(nil, backend)
			record := map[string]any{
				"name": "原名", "id": int64(1 << 60),
				"values": []any{int64(-1 << 60), 1e16, 42, 1.5},
			}
			if err := manager.Set("record", record); err != nil {
				t.Fatal(err)
			}
			want := map[string]any{
				"name": "原名", "id": json.Number("1152921504606846976"),
				"values": []any{json.Number("-1152921504606846976"), 1e16, float64(42), 1.5},
			}
			if err := manager.Update("record", 0, func(value any, found bool) (any, bool, error) {
				if !found || !reflect.DeepEqual(value, want) {
					t.Fatalf("更新前读到 %#v，预期 %#v", value, want)
				}
				value.(map[string]any)["name"] = "新名"
				return value, false, nil
			}); err != nil {
				t.Fatal(err)
			}
			want["name"] = "新名"
			if got, found, err := manager.Get("record"); err != nil || !found || !reflect.DeepEqual(got, want) {
				t.Errorf("更新后读到 %#v，预期 %#v，错误=%v", got, want, err)
			}
			if got, err := manager.GetMany([]string{"record"}); err != nil || !reflect.DeepEqual(got["record"], want) {
				t.Errorf("批量读取结果 %#v，预期 %#v，错误=%v", got, want, err)
			}
		})
	}
}

// 旧版已成功落盘的超大指数仍是合法 JSON，覆盖和删除须继续执行代际校验。
func TestFileCacheLegacyWideNumber(t *testing.T) {
	file, err := cacheDriver.NewFile(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	manager := NewCache(nil, file)
	generation, err := manager.nextFenceGeneration(file)
	if err != nil {
		t.Fatal(err)
	}
	const wide = json.Number("1e400")
	legacy := newCacheValueEnvelope(generation, nil)
	legacy.Value = wide
	for _, key := range []string{"replace", "delete"} {
		if err := file.Set(key, legacy, 0); err != nil {
			t.Fatal(err)
		}
		if value, found, err := manager.Get(key); err != nil || !found || value != wide {
			t.Errorf("原值无法读取，值=%#v，命中=%t，错误=%v", value, found, err)
		}
	}
	if err := manager.Set("replace", "new"); err != nil {
		t.Errorf("旧值无法覆盖，错误=%v", err)
	}
	if got, found, err := manager.Get("replace"); err != nil || !found || got != "new" {
		t.Errorf("覆盖后得到 %#v，命中=%t，错误=%v", got, found, err)
	}
	if err := manager.Forget("delete"); err != nil {
		t.Errorf("旧值无法删除，错误=%v", err)
	}
	if _, found, err := file.Get("delete"); err != nil || found {
		t.Errorf("删除后文件驱动命中=%t，错误=%v", found, err)
	}
}
