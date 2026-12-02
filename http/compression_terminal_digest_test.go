package http

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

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

// 主体尚未提交即中止请求时，超时后继续运行的终结器也不能触及已归还给 net/http 的写入器。
func TestTerminalWriterAfterUncommittedAbort(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": false})
	if err := mustHTTPConfig(t, app).Set("app.server.request_end_timeout_ms", int(requestEndBoundaryTestTimeout.Milliseconds())); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	reported := make(chan error, 1)
	mustHTTPMiddleware(t, app).PipeLifecycle(func(req *fwcontext.Request, next func(*fwcontext.Request) *fwcontext.Response) *fwcontext.Response {
		return next(req)
	}, func(req *fwcontext.Request, _ *fwcontext.Response) {
		var err error
		defer func() {
			if recovered := recover(); recovered != nil {
				err = fmt.Errorf("终结器访问已归还的响应：%v", recovered)
			}
			reported <- err
		}()
		close(entered)
		<-release
		writer, _ := req.ResponseWriter()
		writer.Header().Set("X-After", "private")
		_, err = io.WriteString(writer, "已中止")
	})
	_, err := mustHTTPRoute(t, app).Get("/abort", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(newTestHTTPHandler(t, app))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	resp, err := server.Client().Get(server.URL + "/abort")
	if err == nil {
		resp.Body.Close()
		t.Fatal("客户端未看到提交前中止")
	}
	waitHTTPBoundarySignal(t, entered, "终结器未启动")
	unblock()
	select {
	case err := <-reported:
		if !errors.Is(err, ErrResponseBoundaryCrossed) {
			t.Fatalf("终结器未收到已结束的传输边界：%v", err)
		}
	case <-time.After(requestEndBoundaryTestWait):
		t.Fatal("终结器未退出")
	}
}

// 未完成的终结阶段可以继续使用业务之前保存的映射，网络只能读取业务阶段已发布的深拷贝。
func TestTerminalTimeoutKeepsPublishedTrailers(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(map[bool]string{false: "HTTP1", true: "HTTP2"}[h2], func(t *testing.T) {
			app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": true, "min_size": 1})
			if err := mustHTTPConfig(t, app).Set("app.server.request_end_timeout_ms", int(requestEndBoundaryTestTimeout.Milliseconds())); err != nil {
				t.Fatal(err)
			}
			var saved http.Header
			release, done := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			t.Cleanup(unblock)
			mustHTTPMiddleware(t, app).PipeLifecycle(func(req *fwcontext.Request, next func(*fwcontext.Request) *fwcontext.Response) *fwcontext.Response {
				return next(req)
			}, func(*fwcontext.Request, *fwcontext.Response) {
				defer close(done)
				saved["X-Known"][0] = "incomplete"
				saved.Set(http.TrailerPrefix+"X-Late", "incomplete")
				saved.Set(http.TrailerPrefix+"Repr-Digest", "sha-256=:wrong:")
				<-release
				saved.Set(http.TrailerPrefix+"Content-Digest", "sha-256=:after:")
			})
			_, err := mustHTTPRoute(t, app).Get("/timeout", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				saved = w.Header()
				saved.Set("Trailer", "X-Known")
				if _, err := io.WriteString(w, "原表示"); err != nil {
					t.Error(err)
				}
				if err := http.NewResponseController(w).Flush(); err != nil {
					t.Error(err)
				}
				saved.Set("X-Known", "published")
				saved.Set(http.TrailerPrefix+"X-Late", "published")
			}))
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewUnstartedServer(newTestHTTPHandler(t, app))
			server.EnableHTTP2 = h2
			server.StartTLS()
			defer server.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/timeout", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Accept-Encoding", "gzip")
			resp, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, readErr := io.ReadAll(resp.Body)
			unblock()
			waitHTTPBoundarySignal(t, done, "超时的终结回调未退出")
			if (resp.ProtoMajor == 2) != h2 || readErr != nil || len(body) == 0 || resp.Header.Get("Content-Encoding") != "gzip" ||
				resp.Trailer.Get("Repr-Digest") != "" || resp.Trailer.Get("Content-Digest") != "" ||
				resp.Trailer.Get("X-Known") != "published" || resp.Trailer.Get("X-Late") != "published" {
				t.Fatalf("未完成的终结阶段污染了已提交响应：协议=%s，尾字段=%v，读取=%v", resp.Proto, resp.Trailer, readErr)
			}
		})
	}
}

// 底层也可以添加自己的尾字段，业务删除旧尾字段不应同时删除宿主添加的值。
func TestPublishedTrailersKeepUnderlyingFields(t *testing.T) {
	rec := httptest.NewRecorder()
	tracker := newStatusTrackingResponseWriter(rec)
	const appKey, hostKey = http.TrailerPrefix + "X-App", http.TrailerPrefix + "X-Host"
	tracker.Header().Set(appKey, "old")
	tracker.WriteHeader(http.StatusOK)
	rec.Header().Set(hostKey, "host")
	delete(tracker.Header(), appKey)
	tracker.publishTrailers()
	if rec.Header().Get(appKey) != "" || rec.Header().Get(hostKey) != "host" {
		t.Fatalf("尾字段归属错误：%v", rec.Header())
	}
}

type timingCallbackKey struct{}

type nativeTrailerWriter struct{ http.ResponseWriter }

func (w nativeTrailerWriter) Write(body []byte) (int, error) {
	n, err := w.ResponseWriter.Write(body)
	w.Header().Set("X-Host", "finished")
	return n, err
}

// 外层先预告尾字段，业务拿到自己的头后再调用外层计时器；两者的输出都属于同一响应。
func TestNativeMiddlewareFieldsSurviveResponseCommit(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(map[bool]string{false: "HTTP1", true: "HTTP2"}[h2], func(t *testing.T) {
			app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": false})
			_, err := mustHTTPRoute(t, app).Get("/fields", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/plain")
				r.Context().Value(timingCallbackKey{}).(func())()
				if _, err := io.WriteString(w, "OK"); err != nil {
					t.Error(err)
				}
			}))
			if err != nil {
				t.Fatal(err)
			}
			appHandler := newTestHTTPHandler(t, app)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Trailer", "X-Host")
				timing := func() { w.Header().Add("Server-Timing", "db;dur=7") }
				appHandler.ServeHTTP(nativeTrailerWriter{w}, r.WithContext(context.WithValue(r.Context(), timingCallbackKey{}, timing)))
			}))
			server.EnableHTTP2 = h2
			server.StartTLS()
			defer server.Close()
			resp, err := server.Client().Get(server.URL + "/fields")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || string(body) != "OK" || (resp.ProtoMajor == 2) != h2 || resp.Header.Get("Server-Timing") != "db;dur=7" || resp.Trailer.Get("X-Host") != "finished" {
				t.Fatalf("底层头或预告尾字段丢失：协议=%s，正文=%q，响应头=%v，尾字段=%v，错误=%v", resp.Proto, body, resp.Header, resp.Trailer, err)
			}
		})
	}
}

// 底层可在业务取得映射后、或在实际编码提交后写摘要，两者必须分别回退原表示或中止传输。
func TestNativeDigestUsesPhysicalCommitBoundary(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(map[bool]string{false: "early", true: "late"}[late], func(t *testing.T) {
			rec := httptest.NewRecorder()
			tracker := newStatusTrackingResponseWriter(rec)
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Accept-Encoding", "gzip")
			writer := NewCompressionResponseWriter(tracker, req, 1, nil)
			writer.Header().Set("Content-Type", "text/plain")
			if !late {
				rec.Header().Set("Content-Digest", "sha-256=:original:")
			}
			if _, err := io.WriteString(writer, "OK"); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			if late {
				rec.Header().Set(http.TrailerPrefix+"Repr-Digest", "sha-256=:late:")
			}
			tracker.beginTerminal(false)
			state := &requestServeState{statusWriter: tracker}
			err := state.publishResponseTrailers()
			if late {
				if !errors.Is(err, ErrLateResponseDigest) || !state.abortResponse {
					t.Fatalf("未检测到底层加入的晚到摘要：%v", err)
				}
			} else if err != nil || rec.Body.String() != "OK" || rec.Result().Header.Get("Content-Digest") == "" || rec.Result().Header.Get("Content-Encoding") != "" {
				t.Fatalf("提交前的底层摘要没有参与协商：头=%v，正文=%q，错误=%v", rec.Result().Header, rec.Body.String(), err)
			}
		})
	}
}

// 回滚或提交失败时，外层为原实体刚写入的字段也属于待撤销的元数据。
func TestNativeFieldsAreClearedWhenReplacingResponse(t *testing.T) {
	for _, mode := range []string{"reset", "commit", "hijack"} {
		t.Run(mode, func(t *testing.T) {
			rec := httptest.NewRecorder()
			target := &flusherHijackerCapabilityWriter{optionalCapabilityWriter: &optionalCapabilityWriter{ResponseRecorder: rec}}
			tracker := newStatusTrackingResponseWriter(target)
			tracker.Header().Set("X-Draft", "original")
			writeDraftFields := func() {
				target.Header().Set("Content-Digest", "sha-256=:original:")
				target.Header().Set("Content-Encoding", "br")
				target.Header().Set("Content-Length", "999")
				target.Header().Set("Trailer", "Repr-Digest")
			}
			if mode == "reset" {
				writeDraftFields()
				if !tracker.ResetUncommitted() {
					t.Fatal("未能撤销原实体")
				}
				http.Error(tracker, "replacement", http.StatusInternalServerError)
			} else {
				if err := tracker.BeforeCommit(func(http.Header) error {
					writeDraftFields()
					return errors.New("事务提交失败")
				}); err != nil {
					t.Fatal(err)
				}
				if mode == "hijack" {
					if _, _, err := tracker.Hijack(); err == nil {
						t.Fatal("劫持应报告钩子失败")
					}
				} else {
					tracker.CommitEmpty()
				}
			}
			head := rec.Result().Header
			if rec.Code != http.StatusInternalServerError || head.Get("Content-Digest") != "" || head.Get("Content-Encoding") != "" || head.Get("Trailer") != "" || head.Get("Content-Length") == "999" {
				t.Fatalf("替代响应复用了原实体字段：状态=%d，头=%v", rec.Code, head)
			}
		})
	}
}
