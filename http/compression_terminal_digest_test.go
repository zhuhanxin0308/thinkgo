package http

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

// 终结中间件返回后，客户端只能收到完整的空 406 或明确中止的已编码响应。
func TestTerminalDigestBeforeHTTPExchangeEnds(t *testing.T) {
	for _, mode := range []string{"encoded", "rejected"} {
		for _, h2 := range []bool{false, true} {
			t.Run(mode+"/"+map[bool]string{false: "HTTP1", true: "HTTP2"}[h2], func(t *testing.T) {
				app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": true, "min_size": 1})
				allowTerminal := make(chan struct{})
				mustHTTPMiddleware(t, app).PipeLifecycle(func(req *fwcontext.Request, next func(*fwcontext.Request) *fwcontext.Response) *fwcontext.Response {
					return next(req)
				}, func(req *fwcontext.Request, _ *fwcontext.Response) {
					<-allowTerminal
					writer, ok := req.ResponseWriter()
					if !ok {
						t.Error("终结回调缺少响应写入器")
						return
					}
					writer.Header().Set(http.TrailerPrefix+"Repr-Digest", "sha-256=:original:")
				})
				_, err := mustHTTPRoute(t, app).Get("/terminal", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if mode == "rejected" {
						w.Header().Set("Content-Digest", "sha-256=:original:")
					}
					if _, err := io.WriteString(w, "原表示"); err != nil {
						t.Error(err)
					}
					if err := http.NewResponseController(w).Flush(); err != nil {
						t.Error(err)
					}
				}))
				if err != nil {
					t.Fatal(err)
				}
				server := httptest.NewUnstartedServer(newTestHTTPHandler(t, app))
				server.EnableHTTP2 = h2
				server.StartTLS()
				defer server.Close()
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/terminal", nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Accept-Encoding", "gzip, identity;q=0")
				resp, err := server.Client().Do(req)
				close(allowTerminal)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				body, readErr := io.ReadAll(resp.Body)
				if (resp.ProtoMajor == 2) != h2 || resp.Trailer.Get("Repr-Digest") != "" ||
					mode == "encoded" && (readErr == nil || resp.Header.Get("Content-Encoding") != "gzip") ||
					mode == "rejected" && (readErr != nil || len(body) != 0 || resp.StatusCode != http.StatusNotAcceptable) {
					t.Fatalf("终结后的响应错误：协议=%s，状态=%d，尾字段=%v，读取=%v", resp.Proto, resp.StatusCode, resp.Trailer, readErr)
				}
			})
		}
	}
}
