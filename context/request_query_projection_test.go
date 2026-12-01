package context

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"testing"
)

type incrementingQueryMap map[string]int

func (m incrementingQueryMap) String() string {
	m["calls"]++
	return strconv.Itoa(m["calls"])
}

func TestQueryProjectionIsolatesFormatterReceiver(t *testing.T) {
	req := MustNewRequest(httptest.NewRequest(http.MethodGet, "/", nil))
	input := incrementingQueryMap{"calls": 0}
	req.WithGet(map[string]any{"value": input, "unrelated": "selected"})
	_, _ = req.QueryKeys()
	_, _, _ = req.QueryValuesFor("unrelated")
	for range 2 {
		got, ok, err := req.QueryValuesFor("value")
		if err != nil || !ok || !slices.Equal(got, []string{"1"}) || input["calls"] != 0 {
			t.Fatalf("格式化器改写了已发布的数据或调用者的集合: %v %t %v %v", got, ok, err, input)
		}
	}
}

func TestQueryProjectionPreservesStrictErrorsPresenceAndOwnership(t *testing.T) {
	req := MustNewRequest(httptest.NewRequest(http.MethodGet, "/?a=first&a=last&empty=&bad=%ZZ", nil))
	if _, err := req.QueryKeys(); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("枚举接受了部分解析的查询: %v", err)
	}
	if v, ok, err := req.QueryValuesFor("a"); ok || v != nil || !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("单键读取接受了部分解析: %v %t %v", v, ok, err)
	}
	req.Raw().URL.RawQuery = "a=first&a=last&empty="
	v, ok, err := req.QueryValuesFor("a")
	if err != nil || !ok || !slices.Equal(v, []string{"first", "last"}) {
		t.Fatal(v, ok, err)
	}
	v[0] = "changed"
	if all, err := req.QueryValues(); err != nil || all.Get("a") != "first" {
		t.Fatalf("返回切片污染解析缓存: %v %v", all, err)
	}
	req.Raw().URL.RawQuery = "bad=%ZZ"
	req.WithGet(map[string]any{"nil": nil, "empty": []string{}, "blank": "", "multi": []string{"x", "y"}})
	keys, err := req.QueryKeys()
	slices.Sort(keys)
	if err != nil || !slices.Equal(keys, []string{"blank", "empty", "multi", "nil"}) {
		t.Fatalf("覆盖键未独立于非法原始查询: %v %v", keys, err)
	}
	for key, want := range map[string][]string{"nil": nil, "empty": {}, "blank": {""}, "multi": {"x", "y"}} {
		v, ok, err := req.QueryValuesFor(key)
		if err != nil || !ok || !reflect.DeepEqual(v, want) {
			t.Fatalf("显式覆盖的存在性、空集合或值错误: %s %v %t %v", key, v, ok, err)
		}
		if len(v) != 0 {
			v[0] = "changed"
		}
		again, _, _ := req.QueryValuesFor(key)
		if !reflect.DeepEqual(again, want) {
			t.Fatal("单键读取污染了覆盖值")
		}
	}
	req.WithGet(nil)
	if v, ok, err := req.QueryValuesFor("nil"); err != nil || ok || v != nil {
		t.Fatalf("空覆盖仍应屏蔽原始查询: %v %t %v", v, ok, err)
	}
}
