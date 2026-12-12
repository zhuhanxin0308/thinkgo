package database

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// 旧行没有 Go 类型信息，统一使用 json.Number 保留全部层级的原始数字文本。
func TestDBCacheStoredNumbersRemainExact(t *testing.T) {
	conn := newRecordingCacheConn()
	store, err := NewDB(conn, "think_cache")
	if err != nil {
		t.Fatal(err)
	}
	maxFloat := strconv.FormatFloat(math.MaxFloat64, 'f', 0, 64)
	overflow := strings.Repeat("9", len(maxFloat))
	for _, tc := range []struct {
		name    string
		raw     string
		want    interface{}
		corrupt bool
	}{
		{name: "float-limit", raw: maxFloat, want: json.Number(maxFloat)},
		{name: "exact-int64", raw: strconv.FormatInt(math.MaxInt64, 10), want: json.Number(strconv.FormatInt(math.MaxInt64, 10))},
		{name: "signed-whitespace", raw: " \r\n-" + overflow + "\t", want: json.Number("-" + overflow)},
		{name: "quoted-number", raw: strconv.Quote(overflow), want: overflow},
		{name: "finite-exponent", raw: "2.5e3", want: json.Number("2.5e3")},
		{name: "nested-number", raw: `{"value":42}`, want: map[string]interface{}{"value": json.Number("42")}},
		{name: "null", raw: "null"},
		{name: "wide-fraction", raw: overflow + ".0", want: json.Number(overflow + ".0")},
		{name: "wide-exponent", raw: "1e400", want: json.Number("1e400")},
		{name: "wide-array", raw: "[" + overflow + "]", want: []interface{}{json.Number(overflow)}},
		{name: "wide-object", raw: `{"value":` + overflow + "}", want: map[string]interface{}{"value": json.Number(overflow)}},
		{name: "leading-zero", raw: "0" + overflow, corrupt: true},
		{name: "trailing-document", raw: overflow + " null", corrupt: true},
		{name: "invalid-whitespace", raw: "\u00a0" + overflow, corrupt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := mustStorageKey(t, store, tc.name)
			conn.rows[key] = map[string]interface{}{"key": key, "value": []byte(tc.raw), "expiry": int64(0)}
			value, found, err := store.Get(tc.name)
			if tc.corrupt {
				if found || value != nil || !errors.Is(err, ErrCorruptCacheEntry) {
					t.Fatalf("损坏记录的读取结果为 %v, %t, %v", value, found, err)
				}
				return
			}
			if err != nil || !found || !reflect.DeepEqual(value, tc.want) {
				t.Fatalf("读取结果为 %v (%T), %t, %v，预期 %v (%T)", value, value, found, err, tc.want, tc.want)
			}
		})
	}
}
