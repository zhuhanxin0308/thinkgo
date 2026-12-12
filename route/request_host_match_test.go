package route

import (
	"net/http"
	"net/http/httptest"
	"testing"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

func routerForHostMatchTest(t testing.TB) *Router {
	t.Helper()
	router := NewRouter()
	if _, err := router.Get("/catalog/:id", "Public@Show"); err != nil {
		t.Fatal(err)
	}
	for _, domain := range []struct{ name, handler string }{
		{"api.example.test", "API@Show"},
		{"2001:db8::7", "IPv6@Show"},
	} {
		if err := router.Domain(domain.name, func(group *Group) error {
			_, err := group.Get("/catalog/:id", domain.handler)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := router.Freeze(); err != nil {
		t.Fatal(err)
	}
	return router
}

func TestRouteMatchHostVariants(t *testing.T) {
	router := routerForHostMatchTest(t)
	for _, tc := range []struct{ host, handler string }{
		{"api.example.test", "API@Show"},
		{"  API.EXAMPLE.TEST.  ", "API@Show"},
		{"Api.Example.Test.:8443", "API@Show"},
		{"[2001:db8::7]", "IPv6@Show"},
		{"[2001:db8::7]:8443", "IPv6@Show"},
		{"public.example.test", "Public@Show"},
		{"", "Public@Show"},
	} {
		request := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "http://example.test/catalog/42", nil)).SetHost(tc.host)
		matched, params, err := router.Match(request)
		if err != nil || matched == nil || matched.Handler() != tc.handler || params["id"] != "42" {
			t.Errorf("主机 %q 应匹配 %s，参数=%v，错误=%v，路由=%#v", tc.host, tc.handler, params, err, matched)
		}
		if request.Host() != tc.host {
			t.Errorf("匹配修改了请求主机: %q != %q", request.Host(), tc.host)
		}
	}
}

// 不含域名约束时，相同请求切换到大写主机名也不应额外分配字符串。
func TestMatchWithoutDomainsAvoidsHostCopy(t *testing.T) {
	router := NewRouter()
	want, err := router.Get("/orders/:id", "Order@Read")
	if err != nil {
		t.Fatal(err)
	}
	req := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/orders/7", nil))
	measure := func(host string) float64 {
		req.SetHost(host)
		return testing.AllocsPerRun(100, func() {
			got, params, err := router.Match(req)
			if err != nil || got != want || params["id"] != "7" {
				t.Fatalf("主机 %q 的路由结果错误: %v %v", host, params, err)
			}
		})
	}
	if lower, upper := measure("api.example.test"), measure("API.EXAMPLE.TEST"); upper > lower {
		t.Fatalf("未指定域名时仍复制主机名: 小写 %.0f，大写 %.0f", lower, upper)
	}
}

// 未转义路径只分配用于保存路径段的切片，路径校验和尾斜杠处理仍须一致。
func TestPlainPathReusesNormalizedText(t *testing.T) {
	const path = "/shop/orders/42"
	req := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, path+"/", nil))
	for _, remove := range []bool{false, true} {
		want := path
		if !remove {
			want += "/"
		}
		allocs := testing.AllocsPerRun(100, func() {
			parts, normalized, slash, err := requestPathPartsWithOptions(req, remove)
			if err != nil || len(parts) != 3 || normalized != want || slash == remove {
				t.Fatalf("路径规范化失败: %q %v %v", normalized, parts, err)
			}
		})
		if allocs > 1 {
			t.Fatalf("未转义的路径被重新拼接: %.0f 次分配", allocs)
		}
	}
}

// BenchmarkRouteMatchHostVariants 对比普通 DNS、显式端口和 IPv6 请求的完整动态路由匹配。
func BenchmarkRouteMatchHostVariants(b *testing.B) {
	router := routerForHostMatchTest(b)
	for _, tc := range []struct{ name, host, handler string }{
		{"DNS", "api.example.test", "API@Show"},
		{"DNSPort", "api.example.test:8443", "API@Show"},
		{"IPv6Port", "[2001:db8::7]:8443", "IPv6@Show"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			request := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "http://example.test/catalog/42", nil)).SetHost(tc.host)
			b.ReportAllocs()
			for b.Loop() {
				matched, params, err := router.Match(request)
				if err != nil || matched == nil || matched.Handler() != tc.handler || params["id"] != "42" {
					b.Fatalf("匹配结果与基准场景不符: %v %v %v", matched, params, err)
				}
			}
		})
	}
}
