package http

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// 脱离 ThinkGo 宿主时，关闭方法仍向业务返回错误并阻止标准 HTTP 服务正常结束传输。
func TestStandaloneCompressionLateDigest(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(map[bool]string{false: "HTTP1", true: "HTTP2"}[h2], func(t *testing.T) {
			reported := make(chan error, 1)
			allowLate := make(chan struct{})
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writer := NewCompressionResponseWriter(w, r, 1, nil)
				if _, err := io.WriteString(writer, "已送出的数据"); err != nil {
					t.Error(err)
				}
				if err := writer.FlushError(); err != nil {
					t.Error(err)
				}
				<-allowLate
				writer.Header().Set(http.TrailerPrefix+"Repr-Digest", "sha-256=:fixture:")
				reported <- writer.Close()
			}))
			server.EnableHTTP2 = h2
			server.StartTLS()
			defer server.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Accept-Encoding", "gzip")
			response, err := server.Client().Do(req)
			close(allowLate)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			_, readErr := io.ReadAll(response.Body)
			if closeErr := <-reported; !errors.Is(closeErr, ErrLateResponseDigest) || readErr == nil || response.Trailer.Get("Repr-Digest") != "" {
				t.Fatalf("独立响应未正确中止：业务错误=%v，读取错误=%v，尾部=%v", closeErr, readErr, response.Trailer)
			}
		})
	}
}

// 模拟已经送达状态行和失败页首字节，随后底层写出失败。
type partialFailurePageWriter struct{ http.ResponseWriter }

func (w partialFailurePageWriter) Write(body []byte) (int, error) {
	if len(body) == 0 {
		return 0, nil
	}
	n, err := w.ResponseWriter.Write(body[:1])
	if err == nil {
		err = http.NewResponseController(w.ResponseWriter).Flush()
	}
	return n, errors.Join(err, io.ErrUnexpectedEOF)
}

func TestPartialCommitFailureCannotFinishSuccessfully(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "compression"}[enabled], func(t *testing.T) {
			app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": enabled, "min_size": 1})
			_, err := mustHTTPRoute(t, app).Get("/conflict", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				err := w.(interface {
					BeforeCommit(func(http.Header) error) error
				}).BeforeCommit(func(http.Header) error { return &testCommitFailure{status: http.StatusConflict} })
				if err != nil {
					t.Error(err)
				}
				w.WriteHeader(http.StatusOK)
			}))
			if err != nil {
				t.Fatal(err)
			}
			handler := newTestHTTPHandler(t, app)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handler.ServeHTTP(partialFailurePageWriter{w}, r)
			}))
			defer server.Close()
			response, err := server.Client().Get(server.URL + "/conflict")
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if response.StatusCode != http.StatusConflict || string(body) != "C" || !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("截短的失败页被标记为完成：状态=%d，正文=%q，错误=%v", response.StatusCode, body, err)
			}
		})
	}
}
