package database

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

// 用户字符串、数组及相似标记对象必须保持数据身份，不能被当成内部协议。
func TestDatabaseValueEnvelopeCannotCollideWithUserData(t *testing.T) {
	store, err := NewDB(newRecordingCacheConn(), "cache_records")
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []interface{}{
		databaseValuePrefix + `["integer:int64","42"]`,
		[]interface{}{"integer:int64", "42"},
		map[string]interface{}{"encoding": "integer:int64", "value": "42"},
		nil, true,
	} {
		if err := store.Set("value", value, 0); err != nil {
			t.Fatal(err)
		}
		got, found, err := store.Get("value")
		if err != nil || !found || !reflect.DeepEqual(got, value) {
			t.Fatalf("用户值被误识别：输入=%#v，输出=%#v，命中=%t，错误=%v", value, got, found, err)
		}
	}
}

// 畸形或未知版本的有类型记录明确报错，不能回退为普通业务值。
func TestDatabaseValueEnvelopeRejectsCorruption(t *testing.T) {
	for _, payload := range []string{
		`null`, `{}`, `[]`, `["integer:int64"]`, `["integer:int64","42","extra"]`,
		`["","42"]`, `[true,"42"]`, `["integer:int64",42]`, `["integer:unknown","42"]`,
		`["integer:int64","9223372036854775808"]`, `["integer:uint64","-1"]`,
		`["integer:json-number-wide","1.5"]`, `["integer:int64","01"]`,
		`["integer:int64","42"] null`,
	} {
		if value, err := decodeDatabaseCacheValue(databaseValuePrefix + payload); value != nil || !errors.Is(err, ErrCorruptCacheEntry) {
			t.Errorf("损坏记录被接受：%s，输出=%#v，错误=%v", payload, value, err)
		}
	}
	for _, raw := range []interface{}{nil, int64(42), "!thinkgo-cache-value-v2\n[\"integer:int64\",\"42\"]"} {
		if value, err := decodeDatabaseCacheValue(raw); value != nil || !errors.Is(err, ErrCorruptCacheEntry) {
			t.Errorf("非法记录类型或版本被接受：%#v，%v", raw, err)
		}
	}
}

func TestDatabaseInvalidNumberDoesNotOverwrite(t *testing.T) {
	store, err := NewDB(newRecordingCacheConn(), "cache_records")
	if err != nil {
		t.Fatal(err)
	}
	const original = int64(42)
	if err := store.Set("value", original, 0); err != nil {
		t.Fatal(err)
	}
	for _, value := range []interface{}{json.Number(""), json.Number("01"), json.Number("+1"), func() {}} {
		if err := store.Set("value", value, 0); err == nil {
			t.Fatalf("无法编码的值被接受：%#v", value)
		}
		if got, found, err := store.Get("value"); err != nil || !found || got != original {
			t.Fatalf("编码失败覆盖了旧值：%#v，%t，%v", got, found, err)
		}
	}
}
