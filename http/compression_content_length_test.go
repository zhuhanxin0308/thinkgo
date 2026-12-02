package http

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

// 状态行可以早于公开压缩器提交。HTTP/1 和 HTTP/2 均须保留已经完整写出的定长正文。
func TestCompleteContentLengthRejectsOnlyExtraWrite(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		for _, mode := range []string{"public", "standalone", "buffered", "after-prefix", "zero", "stream", "stream-return"} {
			t.Run(map[bool]string{false: "HTTP1", true: "HTTP2"}[h2]+"/"+mode, func(t *testing.T) {
				app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": false})
				want := "OK"
				if mode == "zero" {
					want = ""
				}
				checkExtra := func(w io.Writer) error {
					n, err := io.WriteString(w, "X")
					if n != 0 || !errors.Is(err, http.ErrContentLength) {
						t.Errorf("追加正文应得到长度拒写：n=%d, err=%v", n, err)
					}
					return err
				}
				var handler any = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					w.Header().Set("Content-Length", strconv.Itoa(len(want)))
					tail := want
					if mode == "after-prefix" {
						if _, err := io.WriteString(w, "O"); err != nil {
							t.Error(err)
						}
						tail = "K"
					}
					writer := NewCompressionResponseWriter(w, req, 1, nil)
					if _, err := io.WriteString(writer, tail); err != nil {
						t.Error(err)
					}
					if mode != "buffered" {
						if err := writer.FlushError(); err != nil {
							t.Error(err)
						}
					}
					checkExtra(writer)
					if n, err := writer.Write(nil); n != 0 || err != nil {
						t.Errorf("空写入有误：%d %v", n, err)
					}
					if err := writer.Close(); err != nil {
						t.Errorf("完整定长响应收尾失败：%v", err)
					}
				})
				if mode == "stream" || mode == "stream-return" {
					handler = func(*fwcontext.Request) *fwcontext.Response {
						return fwcontext.NewResponse().Stream(func(w io.Writer) error {
							w.(http.ResponseWriter).Header().Set("Content-Length", strconv.Itoa(len(want)))
							if _, err := io.WriteString(w, want); err != nil {
								return err
							}
							err := checkExtra(w)
							if mode == "stream-return" {
								return err
							}
							return nil
						})
					}
				}
				var endpoint http.Handler
				if mode == "standalone" {
					endpoint = handler.(http.HandlerFunc)
				} else {
					if _, err := mustHTTPRoute(t, app).Get("/length", handler); err != nil {
						t.Fatal(err)
					}
					endpoint = newTestHTTPHandler(t, app)
				}
				server := httptest.NewUnstartedServer(endpoint)
				server.EnableHTTP2 = h2
				server.StartTLS()
				defer server.Close()
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/length", nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Accept-Encoding", "identity")
				resp, err := server.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				if err != nil || (resp.ProtoMajor == 2) != h2 || resp.StatusCode != http.StatusOK || resp.ContentLength != int64(len(want)) || string(body) != want {
					t.Fatalf("已写满的定长响应有误：协议=%s，状态=%d，正文=%q，错误=%v", resp.Proto, resp.StatusCode, body, err)
				}
			})
		}
	}
}

// 业务层可能先暂存额外正文，再由另一路写满实际响应；关闭缓冲器仍须交付此次拒写。
func TestBufferedCloseWithCompletedLength(t *testing.T) {
	rec := httptest.NewRecorder()
	tracker := newStatusTrackingResponseWriter(rec)
	writer := NewCompressionResponseWriter(tracker, nil, 16, nil)
	tracker.Header().Set("Content-Length", "1")
	if _, err := io.WriteString(writer, "X"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(tracker, "O"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); !errors.Is(err, http.ErrContentLength) {
		t.Fatalf("首次释放缓冲区的长度拒写丢失：%v", err)
	}
	if err := safeCloseCompressionWriter(writer); err != nil || tracker.finalTransportError() != nil || rec.Body.String() != "O" {
		t.Fatalf("额外的缓冲字节损坏已经完成的实体：%q，%v", rec.Body.String(), err)
	}
}

type bufferedPrefixFailureWriter struct{ http.ResponseWriter }

func (w bufferedPrefixFailureWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w bufferedPrefixFailureWriter) Write(body []byte) (int, error) {
	if len(body) < 2 {
		return w.ResponseWriter.Write(body)
	}
	n, err := w.ResponseWriter.Write(body[:1])
	return n, errors.Join(err, io.ErrUnexpectedEOF)
}

// 下层业务暂存一个字节后报告失败；只有提交前显式回滚才可开始新的完整实体。
func TestPartialBufferedBodyErrorFollowsRepresentation(t *testing.T) {
	for _, reset := range []bool{false, true} {
		t.Run(map[bool]string{false: "commit", true: "reset"}[reset], func(t *testing.T) {
			rec := httptest.NewRecorder()
			tracker := newStatusTrackingResponseWriter(rec)
			inner := NewCompressionResponseWriter(tracker, nil, 16, nil)
			outer := NewCompressionResponseWriter(bufferedPrefixFailureWriter{inner}, nil, 1, nil)
			if n, err := io.WriteString(outer, "original"); n != 1 || !errors.Is(err, io.ErrUnexpectedEOF) || tracker.Written() {
				t.Fatalf("内层暂存期间没有报告部分失败：%d %v", n, err)
			}
			if reset {
				if !outer.ResetUncommitted() {
					t.Fatal("未能撤销尚未提交的实体")
				}
				if _, err := io.WriteString(inner, "replacement"); err != nil {
					t.Fatal(err)
				}
			}
			if err := inner.Close(); err != nil {
				t.Fatal(err)
			}
			if err := tracker.finalTransportError(); reset && (err != nil || rec.Body.String() != "replacement") || !reset && !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("最终实体与传输结果不符：%q %v", rec.Body.String(), err)
			}
		})
	}
}

// 已声明的无实体状态和保存于阈值缓冲区的正文，直到公开 Close 才会相遇。
func TestBufferedBodylessRejectionReportedByCloser(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusNotModified} {
		rec := httptest.NewRecorder()
		tracker := newStatusTrackingResponseWriter(rec)
		writer := NewCompressionResponseWriter(tracker, nil, 16, nil)
		writer.Header().Set("Content-Length", "1")
		writer.WriteHeader(status)
		if _, err := io.WriteString(writer, "extra"); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); !errors.Is(err, http.ErrBodyNotAllowed) {
			t.Fatalf("无实体状态 %d 未从关闭操作报告拒写：%v", status, err)
		}
		if err := safeCloseCompressionWriter(writer); err != nil || tracker.finalTransportError() != nil || rec.Code != status || rec.Body.Len() != 0 {
			t.Fatalf("无实体状态 %d 的响应被中止：%v", status, err)
		}
	}
}

func TestCommittedLengthTracksNegotiatedBytes(t *testing.T) {
	for _, coding := range []string{"gzip", "identity"} {
		t.Run(coding, func(t *testing.T) {
			rec := httptest.NewRecorder()
			tracker := newStatusTrackingResponseWriter(rec)
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Accept-Encoding", coding)
			writer := NewCompressionResponseWriter(tracker, req, 1, nil)
			if err := tracker.BeforeCommit(func(h http.Header) error {
				h.Set("Content-Length", "2")
				if coding == "gzip" {
					h["content-length"] = []string{"2"}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(writer, "OK"); err != nil {
				t.Fatal(err)
			}
			n, err := io.WriteString(writer, "X")
			if coding == "identity" && (n != 0 || !errors.Is(err, http.ErrContentLength)) || coding == "gzip" && (n != 1 || err != nil) {
				t.Fatalf("未按提交后的编码和长度限制正文：%d %v", n, err)
			}
			if err := errors.Join(writer.Close(), tracker.finalTransportError()); err != nil {
				t.Fatal(err)
			}
			if coding == "gzip" {
				for range responseFieldValues(rec.Result().Header, "Content-Length") {
					t.Fatalf("动态编码仍使用原实体的长度：%v", rec.Result().Header)
				}
				if rec.Result().Header.Get("Content-Encoding") != "gzip" {
					t.Fatal("缺少已协商的 gzip 编码")
				}
			}
		})
	}
}

// 业务回调同时报告独立错误时，已写满实体也不能把这项错误降级为普通协议拒绝。
func TestStreamJoinedLengthRefusalAndIO(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": false})
	if _, err := mustHTTPRoute(t, app).Get("/mixed", func(*fwcontext.Request) *fwcontext.Response {
		return fwcontext.NewResponse().Stream(func(w io.Writer) error {
			w.(http.ResponseWriter).Header().Set("Content-Length", "2")
			if _, err := io.WriteString(w, "OK"); err != nil {
				return err
			}
			_, err := io.WriteString(w, "X")
			return errors.Join(err, io.ErrUnexpectedEOF)
		})
	}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if got := recover(); got != http.ErrAbortHandler {
			t.Fatalf("独立的回调传输错误未中止请求：%v", got)
		}
	}()
	newTestHTTPHandler(t, app).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/mixed", nil))
}

// 流回调先交付一个超额缓冲块，刷新时收到拒写后仍可补交符合原长度的正文。
func TestStreamMayRecoverFromBufferedFlushRefusal(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(map[bool]string{false: "HTTP1", true: "HTTP2"}[h2], func(t *testing.T) {
			app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": true, "min_size": 16})
			_, err := mustHTTPRoute(t, app).Get("/recover", func(*fwcontext.Request) *fwcontext.Response {
				return fwcontext.NewResponse().Stream(func(w io.Writer) error {
					raw := w.(http.ResponseWriter)
					raw.Header().Set("Content-Length", "2")
					if _, err := io.WriteString(w, "ABC"); err != nil {
						return err
					}
					if err := http.NewResponseController(raw).Flush(); !errors.Is(err, http.ErrContentLength) {
						t.Errorf("刷新没有报告缓冲块越界：%v", err)
					}
					n, err := io.WriteString(w, "OK")
					if n != 2 || err != nil {
						t.Errorf("被拒绝的缓冲块妨碍了重新写入：%d %v", n, err)
					}
					return err
				})
			})
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewUnstartedServer(newTestHTTPHandler(t, app))
			server.EnableHTTP2 = h2
			server.StartTLS()
			defer server.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/recover", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Accept-Encoding", "identity")
			resp, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || string(body) != "OK" || resp.ContentLength != 2 || (resp.ProtoMajor == 2) != h2 {
				t.Fatalf("客户端收到的修正实体不完整：%q，协议=%s，错误=%v", body, resp.Proto, err)
			}
		})
	}
}

func TestFixedLengthKeepsIndependentTransportError(t *testing.T) {
	for _, failure := range []error{http.ErrContentLength, io.ErrUnexpectedEOF} {
		physical := &commitPageTransport{ResponseRecorder: httptest.NewRecorder(), writeError: failure}
		tracker := newStatusTrackingResponseWriter(physical)
		writer := NewCompressionResponseWriter(tracker, nil, 1, nil)
		writer.Header().Set("Content-Length", "2")
		if n, err := io.WriteString(writer, "O"); n != 0 || !errors.Is(err, failure) {
			t.Fatalf("实际写入失败丢失：%d %v", n, err)
		}
		if !errors.Is(writer.Close(), failure) || !errors.Is(tracker.finalTransportError(), failure) {
			t.Fatalf("尚未写满的长度隐藏了底层错误：%v", failure)
		}
	}
}
