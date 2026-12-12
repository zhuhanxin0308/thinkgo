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
