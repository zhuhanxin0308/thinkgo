package exception

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestRenderDebugPageRejectsRemoteHTMLRequest 验证 debug 模式下也不会向远程 HTML 请求暴露源码调试页。
func TestRenderDebugPageRejectsRemoteHTMLRequest(t *testing.T) {
	handler := &Handle{
		App: &mockExceptionApp{debug: true},
		Log: &mockExceptionLogger{},
	}

	req := httptest.NewRequest(http.MethodGet, "http://example.com/debug", nil)
	req.RemoteAddr = "198.51.100.10:4567"
	recorder := httptest.NewRecorder()

	if err := handler.Render(recorder, req, errors.New("debug boom")); err != nil {
		t.Fatalf("渲染远程异常响应失败: %v", err)
	}

	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("远程 HTML 请求应返回 500，实际为 %d", recorder.Code)
	}
	body := recorder.Body.String()
	if strings.Contains(body, "debug boom") {
		t.Fatalf("远程 HTML 请求不应暴露调试异常详情，实际响应为 %s", body)
	}
	if !strings.Contains(body, "Internal Server Error") {
		t.Fatalf("远程 HTML 请求应返回通用错误文案，实际响应为 %s", body)
	}
}

// TestRenderDebugPageRejectsLoopbackProxyRemoteClient 验证本机反代转发远程客户端时不会暴露调试页。
func TestRenderDebugPageRejectsLoopbackProxyRemoteClient(t *testing.T) {
	handler := &Handle{
		App: &mockExceptionApp{debug: true},
		Log: &mockExceptionLogger{},
	}

	req := httptest.NewRequest(http.MethodGet, "http://localhost/debug", nil)
	req.RemoteAddr = "127.0.0.1:4567"
	req.Header.Set("X-Forwarded-For", "198.51.100.10")
	recorder := httptest.NewRecorder()

	if err := handler.Render(recorder, req, errors.New("debug boom")); err != nil {
		t.Fatalf("渲染代理异常响应失败: %v", err)
	}

	body := recorder.Body.String()
	if strings.Contains(body, "debug boom") {
		t.Fatalf("本机反代后的远程请求不应暴露调试异常详情，实际响应为 %s", body)
	}
	if !strings.Contains(body, "Internal Server Error") {
		t.Fatalf("本机反代后的远程请求应返回通用错误文案，实际响应为 %s", body)
	}
}

// 即使代理没有添加来源头，也不能只根据本地连接返回异常细节。
func TestDebugRequiresLocalConnectionAndHost(t *testing.T) {
	for _, tc := range []struct {
		host  string
		allow bool
	}{
		{"localhost", true}, {"LOCALHOST:8080", true}, {"localhost.", true}, {"127.0.0.1:80", true}, {"127.0.0.2", true}, {"[::1]", true}, {"[::1]:8000", true},
		{"", false}, {"example.com", false}, {"dev.localhost", false}, {"127.0.0.1.example.com", false}, {"localhost:0", false}, {"localhost:65536", false}, {"localhost:", false}, {"[localhost]:80", false}, {"localhost@127.0.0.1", false}, {"[::1]extra", false}, {"[::1%eth0]", false}, {"::1", false},
	} {
		r := httptest.NewRequest(http.MethodGet, "http://localhost/debug", nil)
		r.RemoteAddr = "[::1]:1234"
		r.Host = tc.host
		if CanExposeDebugPage(r) != tc.allow {
			t.Errorf("Host %q 的判定不符合预期 %t", tc.host, tc.allow)
		}
		r.RemoteAddr = "203.0.113.27:1234"
		if CanExposeDebugPage(r) {
			t.Errorf("远端连接不能通过本机 Host 取得调试内容 %q", tc.host)
		}
	}
	for _, media := range []string{"text/html", "application/json"} {
		r := httptest.NewRequest(http.MethodGet, "http://public.example.test/debug", nil)
		r.RemoteAddr = "127.0.0.1:5678"
		r.Header.Set("Accept", media)
		w := httptest.NewRecorder()
		h := &Handle{App: &mockExceptionApp{debug: true}}
		if err := h.Render(w, r, errors.New("private detail")); err != nil || w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "private detail") {
			t.Fatalf("外部域名不应收到 %s 调试详情: %v %v", media, w.Code, err)
		}
	}
}

func TestDebugRejectsUnverifiedForwarding(t *testing.T) {
	for _, tc := range []struct {
		header, value string
		allow         bool
	}{
		{"X-Real-IP", "unknown", false}, {"X-Forwarded-For", "127.0.0.1, ", false}, {"Forwarded", "proto=https", false}, {"Forwarded", "for=127.0.0.1, for=unknown", false}, {"Forwarded", "for=127.0.0.1;proto=https", true}, {"X-Forwarded-For", "127.0.0.1, [::1]:80", true},
	} {
		req := httptest.NewRequest(http.MethodGet, "http://localhost/debug", nil)
		req.RemoteAddr = "127.0.0.1:4321"
		req.Header.Set(tc.header, tc.value)
		if CanExposeDebugPage(req) != tc.allow {
			t.Errorf("代理来源判断错误: %s=%q", tc.header, tc.value)
		}
	}
}
