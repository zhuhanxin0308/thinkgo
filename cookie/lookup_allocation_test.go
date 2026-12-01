package cookie

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func cookieLookupFixture(t testing.TB, count int) *Cookie {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	fields := []string{"app_target=value"}
	for index := 1; index < count; index++ {
		fields = append(fields, "other"+strconv.Itoa(index)+"=value")
	}
	request.Header.Set("Cookie", strings.Join(fields, "; "))
	config := DefaultConfig()
	config.Prefix = "app_"
	manager, err := NewCookieForRequest(config, request, nil)
	if err != nil {
		t.Fatal(err)
	}
	return manager
}

// TestCookieNamedLookupAvoidsUnrelatedObjects 验证非目标 Cookie 不再引入逐项对象分配。
func TestCookieNamedLookupAvoidsUnrelatedObjects(t *testing.T) {
	single, many := cookieLookupFixture(t, 1), cookieLookupFixture(t, 40)
	measure := func(manager *Cookie) float64 {
		return testing.AllocsPerRun(100, func() {
			value, found, err := manager.Get("target")
			if err != nil || !found || value != "value" {
				t.Fatalf("普通读取失败: %q %v %v", value, found, err)
			}
		})
	}
	// 允许解析器内部有一次辅助分配，但不能随无关 Cookie 数量逐项分配。
	const maxExtraAllocations = 1
	if small, large := measure(single), measure(many); large > small+maxExtraAllocations {
		t.Fatalf("40 个 Cookie 的读取分配随条目增长: 单项=%v 多项=%v", small, large)
	}
}

func TestCookieNamedLookupRetainsDuplicateAndPrefixRules(t *testing.T) {
	for _, item := range []struct {
		fields []string
		value  string
		found  bool
		err    error
	}{
		{[]string{"unrelated=x; app_target=value"}, "value", true, nil},
		{[]string{"app_target="}, "", true, nil},
		{[]string{`app_target="quoted value"`}, "quoted value", true, nil},
		{[]string{"APP_target=other; target=other"}, "", false, nil},
		{[]string{"app_target=first", "app_target=second"}, "", false, ErrDuplicateCookie},
		{[]string{"app_target=first; app_target=second"}, "", false, ErrDuplicateCookie},
	} {
		manager := cookieLookupFixture(t, 1)
		manager.request.Header["Cookie"] = item.fields
		value, found, err := manager.Get("target")
		if value != item.value || found != item.found || !errors.Is(err, item.err) {
			t.Errorf("名称过滤改变了读取合同: fields=%v value=%q found=%v err=%v", item.fields, value, found, err)
		}
		if exists, err := manager.Has("target"); exists != item.found || !errors.Is(err, item.err) {
			t.Errorf("Has 与 Get 的存在性不一致: %v %v", exists, err)
		}
	}
}

func BenchmarkCookieNamedLookup(b *testing.B) {
	for _, count := range []int{1, 10, 40} {
		b.Run(strconv.Itoa(count), func(b *testing.B) {
			manager := cookieLookupFixture(b, count)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				_, _, _ = manager.Get("target")
			}
		})
	}
}
