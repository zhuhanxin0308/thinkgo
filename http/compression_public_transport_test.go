package http

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func serveTransportCase(t *testing.T, h2 bool, handler http.Handler) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	server.EnableHTTP2 = h2
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func getTransportCase(t *testing.T, server *httptest.Server, coding string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/response", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", coding)
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// 已接收的两个字节构成完整实体，后续被拒绝的业务写入不能中断这次传输。
func TestPublicWriterPreservesCompletedContentLength(t *testing.T) {
	for _, tc := range []struct {
		name      string
		h2, flush bool
	}{{"HTTP1-buffered", false, false}, {"HTTP1-flushed", false, true}, {"HTTP2-buffered", true, false}, {"HTTP2-flushed", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": false})
			_, err := mustHTTPRoute(t, app).Get("/response", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writer := NewCompressionResponseWriter(w, r, 1, nil)
				writer.Header().Set("Content-Length", "2")
				if _, err := io.WriteString(writer, "OK"); err != nil {
					t.Error(err)
				}
				if tc.flush {
					if err := writer.FlushError(); err != nil {
						t.Error(err)
					}
				}
				if n, err := io.WriteString(writer, "X"); n != 0 || !errors.Is(err, http.ErrContentLength) {
					t.Errorf("额外写入应被明确拒绝：字节=%d，错误=%v", n, err)
				}
				if err := writer.Close(); err != nil {
					t.Errorf("完整实体关闭失败：%v", err)
				}
			}))
			if err != nil {
				t.Fatal(err)
			}
			resp := getTransportCase(t, serveTransportCase(t, tc.h2, newTestHTTPHandler(t, app)), "identity")
			body, err := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK || resp.ContentLength != 2 || string(body) != "OK" || err != nil {
				t.Fatalf("定长响应无效：状态=%d，长度=%d，正文=%q，错误=%v", resp.StatusCode, resp.ContentLength, body, err)
			}
		})
	}
}

// 此业务包装器只把首字节送入内层，故内层自身看到一次成功写入。
type partialTransparentWriter struct{ partialFailurePageWriter }

func (w partialTransparentWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func TestPublicNestedWriterPropagatesPartialTransfer(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		for _, coding := range []string{"identity", "gzip"} {
			t.Run(map[bool]string{false: "HTTP1", true: "HTTP2"}[h2]+"/"+coding, func(t *testing.T) {
				app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": true, "min_size": 1})
				_, err := mustHTTPRoute(t, app).Get("/response", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					writer := NewCompressionResponseWriter(partialTransparentWriter{partialFailurePageWriter{w}}, r, 1, nil)
					n, err := io.WriteString(writer, "hello")
					if n != 1 || !errors.Is(err, io.ErrUnexpectedEOF) || !errors.Is(writer.Close(), io.ErrUnexpectedEOF) {
						t.Errorf("调用方未收到部分写入错误：字节=%d，错误=%v", n, err)
					}
				}))
				if err != nil {
					t.Fatal(err)
				}
				resp := getTransportCase(t, serveTransportCase(t, h2, newTestHTTPHandler(t, app)), coding)
				body, err := io.ReadAll(resp.Body)
				if err == nil || len(body) == 0 || coding == "identity" && string(body) != "h" {
					t.Fatalf("部分传输被当作完整响应：字节=%x，错误=%v", body, err)
				}
			})
		}
	}
}

// 内层正常关闭后明确拒绝外层的新操作，原实体仍然完整。
func TestPublicNestedWriterPreservesClosedResponse(t *testing.T) {
	rec := httptest.NewRecorder()
	tracker := newStatusTrackingResponseWriter(rec)
	inner := NewCompressionResponseWriter(tracker, nil, 1, nil)
	outer := NewCompressionResponseWriter(inner, nil, 1, nil)
	if _, err := io.WriteString(inner, "OK"); err != nil {
		t.Fatal(err)
	}
	if err := inner.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(outer, "X"); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("外层未报告已关闭：%v", err)
	}
	if err := outer.FlushError(); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("外层刷新未报告已关闭：%v", err)
	}
	if err := tracker.finalTransportError(); err != nil || rec.Body.String() != "OK" {
		t.Fatalf("正常关闭的响应被破坏：正文=%q，错误=%v", rec.Body.String(), err)
	}
}
