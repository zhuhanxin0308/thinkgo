package testkit

import (
	"net/http"
	"net/http/httptest"
	"testing"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

type inboundTestMetadata struct {
	SSL    bool   `json:"ssl"`
	Scheme string `json:"scheme"`
	Port   int    `json:"port"`
	URI    string `json:"uri"`
	Accept string `json:"accept"`
}

// TestHostJSONUsesInboundRequestMetadata 通过真实内核比较便捷入口与标准入站测试请求。
func TestHostJSONUsesInboundRequestMetadata(t *testing.T) {
	host := New(t, Options{Register: func(app *framework.App) error {
		return app.RegisterRouteLoader(func(app *framework.App) error {
			app.Route().Get("/metadata", func(request *fwcontext.Request) inboundTestMetadata {
				return inboundTestMetadata{request.IsSsl(), request.Scheme(), request.Port(), request.Raw().RequestURI, request.Raw().Header.Get("Accept")}
			})
			return nil
		})
	}})
	for _, fixture := range []struct{ target, canonical string }{
		{target: "/metadata?page=2"},
		{target: "http://example.com/metadata?page=2"},
		{target: "https://example.com/metadata?page=2"},
		{target: "https://example.com:8443/metadata?next=%2Forders"},
		{target: "http://example.com:8080/metadata"},
		{target: "HTTPS://example.com/metadata?page=2", canonical: "https://example.com/metadata?page=2"},
		{target: "HtTpS://example.com:8443/metadata?next=%2FOrders", canonical: "https://example.com:8443/metadata?next=%2FOrders"},
	} {
		target := fixture.target
		t.Run(target, func(t *testing.T) {
			response, err := host.JSON(http.MethodGet, target, nil)
			if err != nil {
				t.Fatal(err)
			}
			got, err := DecodeJSON[inboundTestMetadata](response)
			if err != nil {
				t.Fatal(err)
			}
			inboundTarget := target
			if fixture.canonical != "" {
				// 标准工具仅为小写 https 初始化 TLS；协议名大小写不应改变连接语义。
				inboundTarget = fixture.canonical
			}
			request := httptest.NewRequest(http.MethodGet, inboundTarget, nil)
			if fixture.canonical != "" {
				request.RequestURI = target
			}
			request.Header.Set("Accept", "application/json")
			comparison, err := host.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			want, err := DecodeJSON[inboundTestMetadata](comparison)
			if err != nil || got != want || got.URI == "" {
				t.Fatalf("JSON 入口与真实入站元数据不一致: got=%+v want=%+v err=%v", got, want, err)
			}
		})
	}
}

func TestHostJSONReturnsErrorsForInvalidRequestTargets(t *testing.T) {
	host := New(t, Options{})
	for _, input := range []struct{ method, target string }{
		{"invalid method", "/metadata"},
		{"GET\r\n", "/metadata"},
		{http.MethodGet, "http://%"},
		{http.MethodGet, "/metadata\nnext"},
		{http.MethodGet, "/metadata HTTP/1.1\r\nHost: example.com\r\n\r\n"},
		{http.MethodGet, "relative-without-leading-slash"},
		{http.MethodGet, "https://example.com/%zz"},
	} {
		if response, err := host.JSON(input.method, input.target, nil); err == nil || response != nil {
			t.Fatalf("非法请求应返回错误: method=%q target=%q response=%v err=%v", input.method, input.target, response, err)
		}
	}
}
