package http

import (
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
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

// 内层只接收第一字节并继续缓冲，业务包装器在物理提交前报告失败。
type bufferedPartialWriter struct{ http.ResponseWriter }

func (w bufferedPartialWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w bufferedPartialWriter) Write(body []byte) (int, error) {
	if len(body) <= 1 {
		return w.ResponseWriter.Write(body)
	}
	n, err := w.ResponseWriter.Write(body[:1])
	return n, errors.Join(err, io.ErrUnexpectedEOF)
}

func TestPublicNestedWriterBufferedFailureFollowsResponse(t *testing.T) {
	const body = "接受了首字节的正文"
	for _, reset := range []bool{false, true} {
		t.Run(map[bool]string{false: "close", true: "reset"}[reset], func(t *testing.T) {
			rec := httptest.NewRecorder()
			tracker := newStatusTrackingResponseWriter(rec)
			inner := NewCompressionResponseWriter(tracker, nil, len(body)+1, nil)
			outer := NewCompressionResponseWriter(bufferedPartialWriter{inner}, nil, 1, nil)
			if n, err := io.WriteString(outer, body); n != 1 || !errors.Is(err, io.ErrUnexpectedEOF) || tracker.Written() {
				t.Fatalf("未在内层缓冲阶段报告部分失败：字节=%d，错误=%v", n, err)
			}
			if reset {
				if !outer.ResetUncommitted() {
					t.Fatal("未提交的草稿不能回滚")
				}
				if _, err := io.WriteString(outer, "R"); err != nil {
					t.Fatal(err)
				}
			}
			_ = outer.Close()
			_ = inner.Close()
			err := tracker.finalTransportError()
			if reset {
				if err != nil || rec.Body.String() != "R" {
					t.Fatalf("替换响应仍携带草稿的错误：%q，%v", rec.Body.String(), err)
				}
			} else if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("宿主忽略了后来才提交的部分响应：%q，%v", rec.Body.String(), err)
			}
		})
	}
}

// 调用方先把实体交给缓冲区，直到 Close 才能看到最终提交钩子给出的长度。
func TestPublicWriterReportsBufferedLengthRefusal(t *testing.T) {
	const body = "abc"
	rec := httptest.NewRecorder()
	tracker := newStatusTrackingResponseWriter(rec)
	writer := NewCompressionResponseWriter(tracker, nil, len(body)+1, nil)
	if err := tracker.BeforeCommit(func(h http.Header) error {
		h.Set("Content-Length", "2")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := io.WriteString(writer, body); n != len(body) || err != nil {
		t.Fatalf("未接受全部缓冲：字节=%d，错误=%v", n, err)
	}
	if err := writer.Close(); !errors.Is(err, http.ErrContentLength) || rec.Body.Len() != 0 {
		t.Fatalf("未向实际提交者报告拒写：正文=%q，错误=%v", rec.Body.String(), err)
	}
}

// 另一条写入路径已经完成定长实体，宿主关闭尚有缓冲的包装器时仍应正常结束 HTTP 传输。
func TestHostClosePreservesCompletedContentLength(t *testing.T) {
	rec := httptest.NewRecorder()
	tracker := newStatusTrackingResponseWriter(rec)
	writer := NewCompressionResponseWriter(tracker, nil, len("extra")+1, nil)
	writer.Header().Set("Content-Length", "2")
	if _, err := io.WriteString(writer, "extra"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(tracker, "OK"); err != nil {
		t.Fatal(err)
	}
	if err := safeCloseCompressionWriter(writer); err != nil || rec.Body.String() != "OK" {
		t.Fatalf("宿主把完整实体误判为传输失败：%q，%v", rec.Body.String(), err)
	}
	if err := writer.Close(); !errors.Is(err, http.ErrContentLength) {
		t.Fatalf("包装器没有保留本次缓冲写入的拒绝原因：%v", err)
	}
}

type contextualBodyWriter struct {
	http.ResponseWriter
	transferErr error
}

func (w contextualBodyWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w contextualBodyWriter) Write(body []byte) (int, error) {
	n, err := w.ResponseWriter.Write(body)
	if err != nil {
		err = fmt.Errorf("写入业务实体：%w", err)
	}
	return n, errors.Join(err, w.transferErr)
}

// 业务层可以给协议错误补充上下文，或同时报告独立故障；宿主必须区分这两种结果。
func TestPublicWrappedBodylessRefusalKeepsIndependentFailure(t *testing.T) {
	for _, code := range []int{http.StatusNoContent, http.StatusNotModified} {
		for _, transportErr := range []error{nil, io.ErrUnexpectedEOF} {
			t.Run(fmt.Sprint(code, "/", transportErr), func(t *testing.T) {
				server := serveTransportCase(t, false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					tracker := newStatusTrackingResponseWriter(w)
					inner := NewCompressionResponseWriter(tracker, r, 1, nil)
					inner.WriteHeader(code)
					outer := NewCompressionResponseWriter(contextualBodyWriter{inner, transportErr}, r, 1, nil)
					n, err := io.WriteString(outer, "不能发送的实体")
					if n != 0 || !errors.Is(err, http.ErrBodyNotAllowed) || transportErr != nil && !errors.Is(err, transportErr) {
						t.Errorf("业务未收到正确原因：字节=%d，错误=%v", n, err)
					}
					_ = outer.Close()
					_ = inner.Close()
					if got := tracker.finalTransportError(); !errors.Is(got, transportErr) {
						t.Errorf("宿主未区分协议拒绝与传输故障：%v", got)
					}
				}))
				response := getTransportCase(t, server, "identity")
				body, err := io.ReadAll(response.Body)
				if err != nil || response.StatusCode != code || len(body) != 0 {
					t.Fatalf("无正文响应无效：状态=%d，实体=%q，错误=%v", response.StatusCode, body, err)
				}
			})
		}
	}
}

// 非实体状态上的空写入不传输数据；包装器仍可同时报告独立的网络故障。
func TestPublicWrappedBodylessEmptyWrite(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		for _, transportErr := range []error{nil, io.ErrUnexpectedEOF} {
			t.Run(fmt.Sprint(map[bool]string{false: "HTTP1", true: "HTTP2"}[h2], "/", transportErr), func(t *testing.T) {
				server := serveTransportCase(t, h2, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					tracker := newStatusTrackingResponseWriter(w)
					inner := NewCompressionResponseWriter(tracker, r, 0, nil)
					inner.WriteHeader(http.StatusNotModified)
					outer := NewCompressionResponseWriter(contextualBodyWriter{inner, transportErr}, r, 0, nil)
					n, err := outer.Write(nil)
					if n != 0 || transportErr != nil && !errors.Is(err, transportErr) || err != nil && transportErr == nil && !errors.Is(err, http.ErrBodyNotAllowed) {
						t.Errorf("空写入报告了错误结果：字节=%d，错误=%v", n, err)
					}
					_ = outer.Close()
					_ = inner.Close()
					if got := tracker.finalTransportError(); !errors.Is(got, transportErr) {
						t.Errorf("空写入改变了宿主结果：%v", got)
					}
				}))
				response := getTransportCase(t, server, "identity")
				if response.StatusCode != http.StatusNotModified {
					t.Fatalf("响应状态错误：%d", response.StatusCode)
				}
			})
		}
	}
}

// 缓冲的同级写入器在拥有者提交后被拒绝关闭，其错误不应沿后一层包装器污染有效的 gzip 流。
func TestRewrappedClosedSiblingPreservesOwner(t *testing.T) {
	rec := httptest.NewRecorder()
	tracker := newStatusTrackingResponseWriter(rec)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	owner := NewCompressionResponseWriter(tracker, req, 1, nil)
	sibling := NewCompressionResponseWriter(tracker, req, len("extra")+1, nil)
	if _, err := io.WriteString(sibling, "extra"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(owner, "OK"); err != nil {
		t.Fatal(err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	if err := sibling.Close(); !errors.Is(err, ErrResponseBoundaryCrossed) {
		t.Fatalf("同级没有收到关闭拒绝：%v", err)
	}
	outer := NewCompressionResponseWriter(sibling, req, 1, nil)
	if _, err := io.WriteString(outer, "X"); !errors.Is(err, io.ErrClosedPipe) || !errors.Is(err, ErrResponseBoundaryCrossed) {
		t.Fatalf("新包装器未保留拒绝原因：%v", err)
	}
	if err := errors.Join(safeCloseCompressionWriter(sibling), tracker.finalTransportError()); err != nil {
		t.Fatalf("同级拒绝破坏了宿主的正常传输：%v", err)
	}
	reader, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	body, err := io.ReadAll(reader)
	if err != nil || string(body) != "OK" {
		t.Fatalf("原拥有者的 gzip 实体损坏：%q，%v", body, err)
	}
}

// 无实体状态在缓冲写入后才被确定时，拒绝应由 Close 交给业务，宿主仍能发送合法状态。
func TestBufferedBodylessRefusalReachesCloser(t *testing.T) {
	rec := httptest.NewRecorder()
	tracker := newStatusTrackingResponseWriter(rec)
	writer := NewCompressionResponseWriter(tracker, nil, len("extra")+1, nil)
	writer.WriteHeader(http.StatusNotModified)
	if n, err := io.WriteString(writer, "extra"); n != len("extra") || err != nil {
		t.Fatalf("业务写入未进入缓冲：字节=%d，错误=%v", n, err)
	}
	if err := writer.Close(); !errors.Is(err, http.ErrBodyNotAllowed) {
		t.Fatalf("关闭遗漏了缓冲写入遭到的协议拒绝：%v", err)
	}
	if err := safeCloseCompressionWriter(writer); err != nil || rec.Code != http.StatusNotModified || rec.Body.Len() != 0 {
		t.Fatalf("完整无实体响应不能结束：状态=%d，正文=%q，错误=%v", rec.Code, rec.Body.String(), err)
	}
}

// 框架自己发送 Chunk 或 Stream 时，构建告警、局部拒写和真正的传输失败各自保留含义。
func TestFrameworkSendPreservesCompletedLength(t *testing.T) {
	for _, tc := range []struct {
		name, length                        string
		stream, warning, independent, abort bool
	}{
		{name: "chunks", length: "2"},
		{name: "chunks-with-warning", length: "2", warning: true},
		{name: "stream", length: "2", stream: true},
		{name: "incomplete-chunks", length: "3", abort: true},
		{name: "independent-stream-failure", length: "2", stream: true, independent: true, abort: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": true, "min_size": 1})
			_, err := mustHTTPRoute(t, app).Get("/response", func(req *fwcontext.Request) *fwcontext.Response {
				w, ok := req.ResponseWriter()
				if !ok {
					t.Fatal("请求缺少宿主写入器")
				}
				err := w.(interface {
					BeforeCommit(func(http.Header) error) error
				}).BeforeCommit(func(header http.Header) error {
					header.Set("Content-Length", tc.length)
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				result := fwcontext.NewResponse()
				if tc.warning {
					result.Header("X-Invalid", "a\nb")
					if !errors.Is(result.Error(), fwcontext.ErrInvalidResponseHeader) {
						t.Fatal("构建告警未保留")
					}
				}
				if !tc.stream {
					return result.Chunk([][]byte{[]byte("OK"), []byte("XX")})
				}
				return result.Stream(func(out io.Writer) error {
					if _, err := io.WriteString(out, "OK"); err != nil {
						t.Fatal(err)
					}
					if _, err := io.WriteString(out, "XX"); !errors.Is(err, http.ErrContentLength) {
						t.Fatalf("流业务没有收到长度拒绝：%v", err)
					}
					if tc.independent {
						return io.ErrUnexpectedEOF
					}
					return nil
				})
			})
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "/response", nil)
			request.Header.Set("Accept-Encoding", "identity")
			var recovered any
			func() {
				defer func() { recovered = recover() }()
				newTestHTTPHandler(t, app).ServeHTTP(rec, request)
			}()
			if tc.abort && recovered != http.ErrAbortHandler || !tc.abort && recovered != nil || rec.Code != http.StatusOK || rec.Body.String() != "OK" {
				t.Fatalf("宿主发送结果错误：中止=%v，状态=%d，正文=%q", recovered, rec.Code, rec.Body.String())
			}
		})
	}
}
