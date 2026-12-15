package http

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

func TestDownloadNegotiationClearsRejectedDisposition(t *testing.T) {
	file := filepath.Join(t.TempDir(), "private.txt")
	const body = "private content"
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, threshold := range []int{1, 1024} {
		app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": true, "min_size": threshold})
		router := mustHTTPRoute(t, app)
		if _, err := router.Get("/file", func(*fwcontext.Request) *fwcontext.Response {
			return fwcontext.NewResponse().Download(file, "private.txt")
		}); err != nil {
			t.Fatal(err)
		}
		const custom = "attachment; filename=message.txt"
		if _, err := router.Get("/message", func(*fwcontext.Request) *fwcontext.Response {
			return fwcontext.NewResponse().Header("Content-Disposition", custom).Code(http.StatusNotAcceptable).Content("message")
		}); err != nil {
			t.Fatal(err)
		}
		handler := newTestHTTPHandler(t, app)
		for _, tc := range []struct {
			path, encoding string
			status         int
			wantBody       string
			disposition    string
		}{
			{"/file", "identity", http.StatusOK, body, "attachment; filename=\"private.txt\""},
			{"/file", "gzip, identity;q=0", http.StatusNotAcceptable, "", ""},
			{"/message", "identity", http.StatusNotAcceptable, "message", custom},
		} {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Header.Set("Accept-Encoding", tc.encoding)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)
			header := recorder.Result().Header
			if recorder.Code != tc.status || recorder.Body.String() != tc.wantBody ||
				!strings.HasPrefix(header.Get("Content-Disposition"), tc.disposition) {
				t.Fatalf("协商结果错误，状态=%d，正文=%q，头=%v", recorder.Code, recorder.Body.String(), header)
			}
			if tc.wantBody == "" && (header.Get("Content-Disposition") != "" || header.Get("Content-Type") != "" || header.Get("Content-Length") != "0") {
				t.Errorf("阈值 %d，自动 406 仍然暴露原下载信息 %v", threshold, header)
			}
		}
	}
}

// TestCompressionRejectionsCompleteOnTheWire 验证协商拒绝不是传输故障，HTTP/1 与 HTTP/2 均完整结束。
func TestCompressionRejectionsCompleteOnTheWire(t *testing.T) {
	for _, http2 := range []bool{false, true} {
		for _, scenario := range []string{"small", "large", "flush", "empty-flush", "reset-content", "pre-encoded"} {
			t.Run(scenario+map[bool]string{false: "/http1", true: "/http2"}[http2], func(t *testing.T) {
				app := newTestHTTPApp(t, t.TempDir(), map[string]interface{}{"enable": true, "min_size": 1024})
				router := mustHTTPRoute(t, app)
				var handler interface{} = http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
					writer.Header().Set("Cache-Control", "no-transform")
					writer.Header().Set("Content-Type", "text/plain")
					if scenario == "pre-encoded" {
						writer.Header().Set("Content-Encoding", "gzip")
						compressed := gzip.NewWriter(writer)
						if _, err := io.WriteString(compressed, "ok"); err != nil {
							t.Error(err)
						}
						if err := compressed.Close(); err != nil {
							t.Error(err)
						}
						return
					}
					if scenario == "empty-flush" {
						_ = http.NewResponseController(writer).Flush()
					}
					body := "ok"
					if scenario == "large" {
						body = strings.Repeat(body, 1024)
					}
					_, _ = io.WriteString(writer, body)
					if scenario == "flush" {
						_ = http.NewResponseController(writer).Flush()
					}
				})
				want := http.StatusNotAcceptable
				if scenario == "reset-content" {
					want = http.StatusResetContent
					handler = func(*fwcontext.Request) *fwcontext.Response {
						return fwcontext.NewResponse().Code(http.StatusResetContent)
					}
				}
				if _, err := router.Get("/test", handler); err != nil {
					t.Fatal(err)
				}
				server := httptest.NewUnstartedServer(newTestHTTPHandler(t, app))
				server.EnableHTTP2 = http2
				if http2 {
					server.StartTLS()
				} else {
					server.Start()
				}
				defer server.Close()
				request, err := http.NewRequest(http.MethodGet, server.URL+"/test", nil)
				if err != nil {
					t.Fatal(err)
				}
				request.Header.Set("Accept-Encoding", "gzip,identity;q=0")
				if scenario == "pre-encoded" {
					request.Header.Set("Accept-Encoding", "br,gzip;q=0,identity;q=0")
				}
				response, err := server.Client().Do(request)
				if err != nil {
					t.Fatalf("合法拒绝响应被中断: %v", err)
				}
				defer response.Body.Close()
				body, err := io.ReadAll(response.Body)
				if err != nil || response.StatusCode != want || len(body) != 0 || response.Header.Get("Content-Encoding") != "" {
					t.Fatalf("无实体响应错误: status=%d headers=%v bytes=%d err=%v", response.StatusCode, response.Header, len(body), err)
				}
				if http2 && response.ProtoMajor != 2 {
					t.Fatal("未实际使用 HTTP/2")
				}
			})
		}
	}
}
