package otlp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/telemetry"
)

func TestProviderPreservesCollectorRequestPath(t *testing.T) {
	const privateSegment = "/tenant-private/"
	for _, tc := range []struct{ path, want string }{
		{"", "/"},
		{"/v1/traces", "/v1/traces"},
		{"/collector/a%20b/%25/%3F/%23", "/collector/a%20b/%25/%3F/%23"},
		{"/团队/v1", "/%E5%9B%A2%E9%98%9F/v1"},
		{"/%E5%9B%A2%E9%98%9F/v1", "/%E5%9B%A2%E9%98%9F/v1"},
		{"/团队/a%20b/%252F", "/%E5%9B%A2%E9%98%9F/a%20b/%252F"},
		{"/团队%21blue", "/%E5%9B%A2%E9%98%9F%21blue"},
		{"/a//b/./c", "/a//b/./c"},
		{"/tenant+blue;v=1/@spans", "/tenant+blue;v=1/@spans"},
		{"/a%21b/%5Bv2%5D", "/a%21b/%5Bv2%5D"},
		{"/v1/%252e%252f", "/v1/%252e%252f"},
		{"/文档/%C2%A0/v1", "/%E6%96%87%E6%A1%A3/%C2%A0/v1"},
		{"/v1/%FF", "/v1/%FF"},
		{"/tenant%3Bblue/v1", ""},
		{"/a!b/v1", ""},
		{"/%2E/v1", ""},
		{"/v1%C2%A0", ""},
		{"/a+b/%2B", ""},
		{privateSegment + "team%2Fblue/v1", ""},
		{privateSegment + "%2e%2e/v1", ""},
		{privateSegment + "v1/%61", ""},
		{privateSegment + "v1%20", ""},
		{privateSegment + "%e5%9b%a2", ""},
		{privateSegment + "团队%2Fblue/v1", ""},
		{privateSegment + "团队!blue", ""},
	} {
		t.Run(tc.path, func(t *testing.T) {
			received := make(chan string, 1)
			collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case received <- r.RequestURI:
				default:
					t.Error("单个 Span 收到额外的导出请求")
				}
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(collector.Close)
			app, configuration := telemetryProviderTestApp(t)
			values := enabledTelemetryValues()
			values["endpoint"] = collector.URL + tc.path
			configuration.Set("telemetry", values)
			provider := NewProvider()
			t.Cleanup(func() { _ = provider.Shutdown(app) })
			err := provider.Initialize(app)
			if err != nil {
				if tc.want != "" || !strings.Contains(err.Error(), "telemetry.endpoint") || !strings.Contains(err.Error(), "无损") {
					t.Fatalf("Collector 路径校验结果错误: %v", err)
				}
				if strings.Contains(err.Error(), privateSegment) || provider.sdk != nil {
					t.Fatalf("不可表示的路径应在创建 SDK 前拒绝并保护配置内容: %v", err)
				}
				select {
				case uri := <-received:
					t.Fatalf("校验失败却向 Collector 发送了请求: %s", uri)
				default:
				}
				return
			}
			tracing, err := framework.ResolveServiceAs[*telemetry.Tracing](app, framework.ServiceTelemetry)
			if err != nil {
				t.Fatal(err)
			}
			ctx, _ := tracing.StartServer(t.Context(), nil, http.MethodGet, "/orders", "orders.test")
			telemetry.EndHTTPServer(ctx, http.StatusOK, nil)
			if err := provider.Shutdown(app); err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-received:
				if tc.want == "" || got != tc.want {
					t.Fatalf("目标路径不应被静默改写: 实际 RequestURI=%q，允许的目标=%q", got, tc.want)
				}
			default:
				t.Fatal("已启用的 Provider 未导出 Span")
			}
		})
	}
}
