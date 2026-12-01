package http

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

type networkFlushFailureWriter struct {
	http.ResponseWriter
	failure error
	flushes int
}

type legacyNetworkFlushFailureWriter struct{ *networkFlushFailureWriter }

func (w *legacyNetworkFlushFailureWriter) Flush() { _ = w.FlushError() }

func (w *networkFlushFailureWriter) FlushError() error {
	w.flushes++
	return w.failure
}

func TestChunkFlushErrorCrossesFrameworkWriterLayers(t *testing.T) {
	for _, compression := range []bool{false, true} {
		for _, legacy := range []bool{false, true} {
			t.Run(map[bool]string{false: "status", true: "compression"}[compression]+map[bool]string{false: "/error-only", true: "/legacy"}[legacy], func(t *testing.T) {
				failure := errors.New("网络刷新已失败")
				recorder := httptest.NewRecorder()
				target := &networkFlushFailureWriter{ResponseWriter: recorder, failure: failure}
				var rawWriter http.ResponseWriter = target
				if legacy {
					rawWriter = &legacyNetworkFlushFailureWriter{target}
				}
				app := newTestHTTPApp(t, t.TempDir(), map[string]interface{}{"enable": compression, "min_size": 1})
				var sendErr error
				mustHTTPMiddleware(t, app).Pipe(func(request *fwcontext.Request, _ func(*fwcontext.Request) *fwcontext.Response) *fwcontext.Response {
					writer, _ := request.ResponseWriter()
					sendErr = fwcontext.NewResponse().ContentType("text/plain").Chunk([][]byte{[]byte("first"), []byte("second")}).Send(writer)
					return fwcontext.NewCommittedResponse(http.StatusOK)
				})
				request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/flush", nil)
				request.Header.Set("Accept-Encoding", "gzip")
				func() {
					defer func() {
						if recovered := recover(); recovered != nil && recovered != http.ErrAbortHandler {
							panic(recovered)
						}
					}()
					newTestHTTPHandler(t, app).ServeHTTP(rawWriter, request)
				}()
				if !errors.Is(sendErr, failure) || !fwcontext.IsResponseTransmissionError(sendErr) || target.flushes != 1 {
					t.Fatalf("完整写入链必须保留首次刷新失败：err=%v flushes=%d", sendErr, target.flushes)
				}
				body := recorder.Body.Bytes()
				if compression {
					reader, err := gzip.NewReader(bytes.NewReader(body))
					if err != nil {
						t.Fatal(err)
					}
					// 已提交的压缩响应可能被中止；只检查发送前缀，不要求错误响应补齐 gzip 尾部。
					body, _ = io.ReadAll(reader)
					_ = reader.Close()
				}
				if string(body) != "first" {
					t.Fatalf("刷新失败后不得继续发送下一块或追加错误页：%q", body)
				}
			})
		}
	}
}

func TestEmptySendDoesNotForceDeferredCompressionCommit(t *testing.T) {
	for _, stream := range []bool{false, true} {
		target := httptest.NewRecorder()
		status := newStatusTrackingResponseWriter(target)
		hookCalls := 0
		if err := status.BeforeCommit(func(http.Header) error { hookCalls++; return nil }); err != nil {
			t.Fatal(err)
		}
		writer := NewCompressionResponseWriter(status, httptest.NewRequest(http.MethodGet, "/", nil), 1024, nil)
		writer.bodyPolicy = status
		response := fwcontext.NewResponse()
		if stream {
			response.Stream(func(io.Writer) error { return nil })
		}
		if err := response.Send(writer); err != nil || hookCalls != 0 || status.Written() {
			t.Fatalf("空响应不得为读取提交结果而强制刷新：err=%v hooks=%d", err, hookCalls)
		}
		if err := writer.Close(); err != nil || hookCalls != 1 || !status.Written() {
			t.Fatalf("延迟响应仍应在关闭时完成提交：err=%v hooks=%d", err, hookCalls)
		}
	}
}

func TestEmptySendJoinsConstructionAndCommitErrors(t *testing.T) {
	recorder := httptest.NewRecorder()
	status := newStatusTrackingResponseWriter(recorder)
	failure := errors.New("持久化失败")
	if err := status.BeforeCommit(func(http.Header) error { return failure }); err != nil {
		t.Fatal(err)
	}
	response := fwcontext.NewResponse().Header("X-Test", "invalid\nvalue").NoContent()
	err := response.Send(adaptResponseWriterCapabilities(status, recorder))
	if !errors.Is(err, failure) || !errors.Is(err, fwcontext.ErrInvalidResponseHeader) || !fwcontext.IsResponseTransmissionError(err) {
		t.Fatalf("构造错误和同步提交错误都必须保留：%v", err)
	}
	if recorder.Code != http.StatusInternalServerError || recorder.Body.String() != http.StatusText(http.StatusInternalServerError) {
		t.Fatalf("同步失败后不得再次追加正文：status=%d body=%q", recorder.Code, recorder.Body.String())
	}
}

func TestSendReportsSynchronousCommitFailureForEveryEmptyEntity(t *testing.T) {
	file := filepath.Join(t.TempDir(), "empty.txt")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fixtures := []struct {
		name   string
		status int
		make   func() *fwcontext.Response
	}{
		{"204", http.StatusNoContent, func() *fwcontext.Response { return fwcontext.NewResponse().NoContent() }},
		{"205", http.StatusResetContent, func() *fwcontext.Response { return fwcontext.NewResponse().Code(http.StatusResetContent) }},
		{"304", http.StatusNotModified, func() *fwcontext.Response { return fwcontext.NewResponse().Code(http.StatusNotModified) }},
		{"empty", http.StatusOK, fwcontext.NewResponse},
		{"empty-content", http.StatusOK, func() *fwcontext.Response { return fwcontext.NewResponse().Content("") }},
		{"empty-chunks", http.StatusOK, func() *fwcontext.Response { return fwcontext.NewResponse().Chunk(nil) }},
		{"empty-stream", http.StatusOK, func() *fwcontext.Response {
			return fwcontext.NewResponse().Stream(func(io.Writer) error { return nil })
		}},
		{"empty-file", http.StatusOK, func() *fwcontext.Response { return fwcontext.NewResponse().Download(file, "empty.txt") }},
		{"nonempty-control", http.StatusOK, func() *fwcontext.Response { return fwcontext.NewResponse().Content("business") }},
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for _, fail := range []bool{false, true} {
			for _, fixture := range fixtures {
				t.Run(method+"/"+fixture.name+map[bool]string{false: "/success", true: "/failure"}[fail], func(t *testing.T) {
					app := newTestHTTPApp(t, t.TempDir(), map[string]interface{}{"enable": false})
					failure := &testCommitFailure{status: http.StatusConflict}
					var sendErr error
					hookCalls := 0
					mustHTTPMiddleware(t, app).Pipe(func(request *fwcontext.Request, _ func(*fwcontext.Request) *fwcontext.Response) *fwcontext.Response {
						writer, _ := request.ResponseWriter()
						registrar := writer.(interface {
							BeforeCommit(func(http.Header) error) error
						})
						if err := registrar.BeforeCommit(func(http.Header) error {
							hookCalls++
							if fail {
								return failure
							}
							return nil
						}); err != nil {
							t.Fatal(err)
						}
						sendErr = fixture.make().Send(writer)
						return fwcontext.NewCommittedResponse(fixture.status)
					})
					recorder := httptest.NewRecorder()
					newTestHTTPHandler(t, app).ServeHTTP(recorder, httptest.NewRequest(method, "http://127.0.0.1/commit", nil))
					wantStatus := fixture.status
					if fail {
						wantStatus = http.StatusConflict
						if !errors.Is(sendErr, failure) || !fwcontext.IsResponseTransmissionError(sendErr) {
							t.Errorf("同步提交失败必须由 Send 返回并保留身份：%v", sendErr)
						}
					} else if sendErr != nil {
						t.Errorf("正常提交返回错误：%v", sendErr)
					}
					if recorder.Code != wantStatus || hookCalls != 1 || method == http.MethodHead && recorder.Body.Len() != 0 {
						t.Fatalf("状态、钩子或 HEAD 契约错误：status=%d hooks=%d body=%q", recorder.Code, hookCalls, recorder.Body.String())
					}
					if fail && method == http.MethodGet && recorder.Body.String() != http.StatusText(wantStatus) {
						t.Fatalf("失败响应只能发送一份安全正文：%q", recorder.Body.String())
					}
				})
			}
		}
	}
}
