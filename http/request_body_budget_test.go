package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

func TestOutstandingBodyConfig(t *testing.T) {
	server, _, err := parseHTTPApplicationConfig(map[string]any{})
	if err != nil || server.MaxOutstandingBodyBytes != 256<<20 {
		t.Fatalf("默认总预算错误: %v %v", server, err)
	}
	for _, invalid := range []any{0, -1, 1.5, "bad"} {
		if _, _, err := parseHTTPApplicationConfig(map[string]any{"server": map[string]any{"max_outstanding_body_bytes": invalid}}); err == nil {
			t.Fatalf("接受了非法总预算: %v", invalid)
		}
	}
}

// 手工 Run 占用的预算必须约束同一应用上的 ServeHTTP，并在 End 后释放。
func TestRequestBodyBudgetAcrossHosts(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": false})
	const single, total = 8, 12
	for key, value := range map[string]int{"max_body_bytes": single, "max_outstanding_body_bytes": total} {
		if err := mustHTTPConfig(t, app).Set("app.server."+key, value); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := mustHTTPRoute(t, app).Post("/upload", func(*fwcontext.Request) string { return "ok" }); err != nil {
		t.Fatal(err)
	}
	first, second := newTestHTTPHandler(t, app), newTestHTTPHandler(t, app)
	newBody := func(body string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "http://example.com/upload", strings.NewReader(body))
		r.Header.Set("Content-Type", "text/plain")
		return r
	}
	held := first.Run(fwcontext.MustNewRequest(newBody("12345678")))
	defer first.End(held)
	if got := app.RequestTaskSnapshot(); held.GetCode() != http.StatusOK || got.ReservedBodyBytes != single {
		t.Fatalf("手工运行未保留预算: %d %+v", held.GetCode(), got)
	}
	check := func(req *http.Request, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		second.ServeHTTP(w, req)
		if w.Code != want || want == http.StatusServiceUnavailable && w.Header().Get("Retry-After") == "" {
			t.Fatalf("收到 %d %v, 期望 %d", w.Code, w.Header(), want)
		}
	}
	check(newBody("1234"), http.StatusOK)
	check(newBody("12345"), http.StatusServiceUnavailable)
	check(httptest.NewRequest(http.MethodPost, "http://example.com/upload", nil), http.StatusOK)
	unknown := newBody("a")
	unknown.ContentLength = -1
	check(unknown, http.StatusServiceUnavailable)
	unknown = newBody("a")
	unknown.ContentLength = 0
	denied := second.Run(fwcontext.MustNewRequest(unknown))
	if denied.GetCode() != http.StatusServiceUnavailable || denied.GetHeader("Retry-After") == "" {
		t.Fatal("手动入口未拒绝未知长度请求")
	}
	second.End(denied)
	if got := app.RequestTaskSnapshot(); got.ReservedBodyBytes != single || got.Active != 1 {
		t.Fatalf("被拒绝的请求改变了占用: %+v", got)
	}
	first.End(held)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := app.WaitRequestTasks(ctx); err != nil {
		t.Fatal(err)
	}
	unknown = newBody("abc")
	unknown.ContentLength = -1
	check(unknown, http.StatusOK)
	check(newBody("123456789"), http.StatusRequestEntityTooLarge)
	if got := app.RequestTaskSnapshot(); got.ReservedBodyBytes != 0 || got.Active != 0 {
		t.Fatalf("请求结束后预算未归零: %+v", got)
	}
}

// 响应已返回而中间件仍在收尾时，字节要和任务槽一起保留。
func TestBodyBudgetSurvivesCleanupTimeout(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": false})
	const payload = "data"
	for key, value := range map[string]int{"max_body_bytes": len(payload), "max_outstanding_body_bytes": len(payload), "request_end_timeout_ms": 20} {
		if err := mustHTTPConfig(t, app).Set("app.server."+key, value); err != nil {
			t.Fatal(err)
		}
	}
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	mustHTTPMiddleware(t, app).PipeLifecycle(
		func(req *fwcontext.Request, next func(*fwcontext.Request) *fwcontext.Response) *fwcontext.Response {
			return next(req)
		},
		func(*fwcontext.Request, *fwcontext.Response) { <-gate },
	)
	if _, err := mustHTTPRoute(t, app).Post("/work", func(*fwcontext.Request) string { return "ok" }); err != nil {
		t.Fatal(err)
	}
	handler := newTestHTTPHandler(t, app)
	post := func(want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "http://example.com/work", strings.NewReader(payload))
		req.Header.Set("Content-Type", "text/plain")
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		if recorder.Code != want {
			t.Fatalf("实际状态 %d，期望 %d", recorder.Code, want)
		}
	}
	post(http.StatusOK)
	post(http.StatusServiceUnavailable)
	if got := app.RequestTaskSnapshot(); got.ReservedBodyBytes != int64(len(payload)) || got.Active != 1 {
		t.Fatalf("超时过早释放: %+v", got)
	}
	release()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := app.WaitRequestTasks(ctx); err != nil {
		t.Fatal(err)
	}
	post(http.StatusOK)
	if err := app.WaitRequestTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if got := app.RequestTaskSnapshot(); got.ReservedBodyBytes != 0 || got.Active != 0 {
		t.Fatalf("收尾泄漏: %+v", got)
	}
}

// Go 的 HTTP/2 服务端即使收到空请求也会提供正文流；未知长度则明确标为 -1。
func TestHTTP2BodylessStreamDoesNotExhaustBudget(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": false})
	h := newTestHTTPHandler(t, app)
	const maxBody int64 = 8
	h.srvConf.MaxBodyBytes = maxBody
	h.srvConf.MaxOutstandingBodyBytes = maxBody
	for _, length := range []int64{0, 0, -1} {
		r := httptest.NewRequest(http.MethodGet, "https://example.com/", strings.NewReader(""))
		r.Proto = "HTTP/2.0"
		r.ProtoMajor, r.ProtoMinor = 2, 0
		r.ContentLength = length
		if r.Body == nil || r.Body == http.NoBody {
			t.Fatal("用例需要非空的流对象")
		}
		task, err := h.acquireRequestTask(r)
		if err != nil {
			t.Fatalf("HTTP/2 请求长度 %d 被误拒: %v", length, err)
		}
		defer task.Release()
		want := int64(0)
		if length < 0 {
			want = maxBody
		}
		if got := app.RequestTaskSnapshot().ReservedBodyBytes; got != want {
			t.Fatalf("HTTP/2 请求长度 %d 预留 %d，期望 %d", length, got, want)
		}
	}
}
