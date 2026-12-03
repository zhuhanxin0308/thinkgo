package cachevalue

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// 公共整数类型跨 JSON 后端保持原值，普通值保持由后端编码的职责边界。
func TestIntegerEncodingRoundTrip(t *testing.T) {
	values := []interface{}{
		nil, true, "plain", int(42), uint(42), float64(1.5),
		int64(math.MinInt64), int64(math.MaxInt64), int64(0),
		uint64(math.MaxUint64), uint64(0),
		json.Number("0"), json.Number("-0"), json.Number("9223372036854775807"),
		json.Number("9223372036854775808"), json.Number("-" + strings.Repeat("9", 400)),
		json.Number("1.5"), json.Number("1e400"),
	}
	if strconv.IntSize == 64 {
		wide := int64(maxExactFloatInteger + 1)
		values = append(values, int(wide), int(-wide), uint(wide))
	}
	for _, value := range values {
		encoded, kind := EncodeInteger(value)
		if kind != "" {
			payload, err := json.Marshal(encoded)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(payload, &encoded); err != nil {
				t.Fatal(err)
			}
		}
		got, err := DecodeInteger(encoded, kind)
		if err != nil || !reflect.DeepEqual(got, value) {
			t.Errorf("整数往返改变原值：输入=%#v (%T)，输出=%#v (%T)，错误=%v", value, value, got, got, err)
		}
	}
}

// 类型标记不能绕过 JSON 整数语法、符号、机器范围或已知编码集合。
func TestIntegerEncodingRejectsCorruption(t *testing.T) {
	for _, tc := range []struct {
		value interface{}
		kind  string
	}{
		{json.Number("42"), "integer:int64"}, {"42", "unknown:int64"}, {"42", "integer:unknown"},
		{"", "integer:int64"}, {"+1", "integer:int64"}, {"01", "integer:uint64"},
		{"1.0", "integer:int64"}, {"1e3", "integer:json-number-wide"},
		{"9223372036854775808", "integer:int64"}, {"9223372036854775808", "integer:json-number"},
		{"18446744073709551616", "integer:uint64"}, {"-1", "integer:uint64"},
		{"1 null", "integer:json-number-wide"}, {"null", "integer:json-number-wide"},
	} {
		if value, err := DecodeInteger(tc.value, tc.kind); !errors.Is(err, ErrInvalidEncoding) || value != nil {
			t.Errorf("损坏编码被接受：%#v，%s，输出=%#v，错误=%v", tc.value, tc.kind, value, err)
		}
	}
	if strconv.IntSize == 32 {
		for _, tc := range []struct{ value, kind string }{{"2147483648", "integer:int"}, {"4294967296", "integer:uint"}} {
			if _, err := DecodeInteger(tc.value, tc.kind); !errors.Is(err, ErrInvalidEncoding) {
				t.Errorf("平台整数溢出被接受：%+v，%v", tc, err)
			}
		}
	}
}

func TestValidateNumber(t *testing.T) {
	for _, value := range []interface{}{nil, "", int64(42), json.Number("-0"), json.Number("1.5"), json.Number("1e400")} {
		if err := ValidateNumber(value); err != nil {
			t.Errorf("合法值被拒绝：%#v，%v", value, err)
		}
	}
	for _, value := range []json.Number{"", "01", "+1", "NaN", " 1", "1 ", "1e", "null"} {
		if err := ValidateNumber(value); err == nil {
			t.Errorf("非法 JSON 数字被接受：%q", value)
		}
		if _, kind := EncodeInteger(value); kind != "" {
			t.Errorf("非法数字绕过后端校验进入整数编码：%q，%s", value, kind)
		}
	}
}
