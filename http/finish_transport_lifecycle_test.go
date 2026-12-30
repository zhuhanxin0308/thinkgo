package http

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

// 终结阶段完成后，宿主应观察传输结果，并保留实际选定表示的元数据。
func TestFinishTransportAfterTermination(t *testing.T) {
	const tag = `"document"`
	for _, test := range []struct {
		name        string
		status      int
		contentType string
		encoding    string
		wantStatus  int
		wantTag     string
		wantAbort   bool
	}{
		{"编码响应的最终摘要", http.StatusOK, "text/plain", "gzip", http.StatusOK, "", true},
		{"拒绝表示后清除原标签", http.StatusOK, "image/png", "gzip, identity;q=0", http.StatusNotAcceptable, "", false},
		{"未修改的表示保留标签", http.StatusNotModified, "text/plain", "gzip", http.StatusNotModified, tag, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": true, "min_size": 1})
			response := httptest.NewRecorder()
			mustHTTPMiddleware(t, app).PipeLifecycle(
				func(request *fwcontext.Request, next func(*fwcontext.Request) *fwcontext.Response) *fwcontext.Response {
					return next(request)
				},
				func(request *fwcontext.Request, _ *fwcontext.Response) {
					writer, _ := request.ResponseWriter()
					if test.wantAbort {
						// 编码器已归还；计算真实输出的摘要也已经错过表示协商阶段。
						sum := sha256.Sum256(response.Body.Bytes())
						writer.Header().Set("Content-Digest", "sha-256=:"+base64.StdEncoding.EncodeToString(sum[:])+":")
						panic("终结回调失败")
					}
					writer.Header().Set("ETag", tag)
					if test.wantStatus == http.StatusNotAcceptable {
						panic("终结回调失败")
					}
				},
			)
			_, err := mustHTTPRoute(t, app).Get("/result", func() *fwcontext.Response {
				response := fwcontext.NewResponse().Code(test.status).ContentType(test.contentType)
				if test.status == http.StatusNotModified {
					return response.Header("ETag", tag)
				}
				return response.Content("response")
			})
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(http.MethodGet, "/result", nil)
			request.Header.Set("Accept-Encoding", test.encoding)
			recovered := serveTerminalTransport(newTestHTTPHandler(t, app), response, request)
			if recovered != nil && recovered != http.ErrAbortHandler {
				t.Fatalf("宿主异常：%v", recovered)
			}
			if (recovered == http.ErrAbortHandler) != test.wantAbort || response.Code != test.wantStatus || response.Header().Get("ETag") != test.wantTag {
				t.Fatalf("收尾后的传输结果错误：状态=%d 标签=%q 错误=%v", response.Code, response.Header().Get("ETag"), recovered)
			}
			if test.wantAbort && response.Header().Get("Content-Encoding") != "gzip" {
				t.Fatal("测试未经过已提交的 gzip 表示")
			}
			if test.wantStatus != http.StatusOK && response.Body.Len() != 0 {
				t.Fatalf("无实体响应写入了 %d 字节", response.Body.Len())
			}
		})
	}
}

// 监督任务超时后仍持有请求，宿主只能根据进入收尾前的表示状态作出传输决定。
func TestFinishTransportWithPendingTermination(t *testing.T) {
	for _, encoding := range []string{"gzip", "identity"} {
		t.Run(encoding, func(t *testing.T) {
			app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": true, "min_size": 1})
			release := make(chan struct{})
			writer := &pendingTerminationWriter{ResponseRecorder: httptest.NewRecorder()}
			started := make(chan struct{})
			t.Cleanup(func() {
				close(release)
				wait, cancel := context.WithTimeout(context.Background(), protocolTestTimeout)
				defer cancel()
				if err := app.WaitRequestTasks(wait); err != nil {
					t.Errorf("等待收尾任务失败：%v", err)
				}
			})
			mustHTTPMiddleware(t, app).PipeLifecycle(
				func(request *fwcontext.Request, next func(*fwcontext.Request) *fwcontext.Response) *fwcontext.Response {
					return next(request)
				},
				func(*fwcontext.Request, *fwcontext.Response) {
					writer.pending.Store(true)
					close(started)
					<-release
				},
			)
			if _, err := mustHTTPRoute(t, app).Get("/result", func() string { return "response" }); err != nil {
				t.Fatal(err)
			}
			host := newTestHTTPHandler(t, app)
			if err := host.ensureInitialized(); err != nil {
				t.Fatal(err)
			}
			host.srvConf.RequestEndTimeout = 20 * time.Millisecond
			request := httptest.NewRequest(http.MethodGet, "/result", nil)
			request.Header.Set("Accept-Encoding", encoding)
			recovered := serveTerminalTransport(host, writer, request)
			select {
			case <-started:
			case <-time.After(protocolTestTimeout):
				t.Fatal("终结回调没有进入等待")
			}
			if encoding == "gzip" && recovered != http.ErrAbortHandler || encoding == "identity" && recovered != nil {
				t.Fatalf("监督超时后的传输决定错误：%v", recovered)
			}
			if writer.reads.Load() != 0 {
				t.Fatal("终结回调尚未完成，宿主已读取底层 Header")
			}
		})
	}
}

type pendingTerminationWriter struct {
	*httptest.ResponseRecorder
	pending atomic.Bool
	reads   atomic.Int32
}

func (writer *pendingTerminationWriter) Header() http.Header {
	if writer.pending.Load() {
		writer.reads.Add(1)
	}
	return writer.ResponseRecorder.Header()
}

func serveTerminalTransport(handler *Http, writer http.ResponseWriter, request *http.Request) (recovered any) {
	defer func() { recovered = recover() }()
	handler.ServeHTTP(writer, request)
	return nil
}

type terminalTrailerWriter struct{ http.ResponseWriter }

func (writer terminalTrailerWriter) Write(body []byte) (int, error) {
	n, err := writer.ResponseWriter.Write(body)
	writer.Header().Set("X-Host", "completed")
	return n, err
}

// 外层中间件及底层写入器分别持有原生 Header；框架不能覆盖它们合法加入的字段。
func TestFinishTransportPreservesHostFields(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": false})
	type sampleKey struct{}
	_, err := mustHTTPRoute(t, app).Get("/sample", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		r.Context().Value(sampleKey{}).(func())()
		if _, err := io.WriteString(w, "response"); err != nil {
			t.Error(err)
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	host := newTestHTTPHandler(t, app)
	outer := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Trailer", "X-Host")
		sample := func() { w.Header().Add("Server-Timing", "database;dur=1") }
		host.ServeHTTP(terminalTrailerWriter{w}, r.WithContext(context.WithValue(r.Context(), sampleKey{}, sample)))
	})
	recorder := httptest.NewRecorder()
	outer.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/sample", nil))
	response := recorder.Result()
	defer response.Body.Close()
	if response.Header.Get("Server-Timing") != "database;dur=1" || response.Trailer.Get("X-Host") != "completed" {
		t.Fatalf("宿主字段在框架收尾时丢失：header=%v trailer=%v", response.Header, response.Trailer)
	}

	// 通过真实传输验证框架和宿主同时写入响应字段时的物理提交结果。
	for _, h2 := range []bool{false, true} {
		t.Run(map[bool]string{false: "HTTP1", true: "HTTP2"}[h2], func(t *testing.T) {
			server := serveTransportCase(t, h2, outer)
			resp, err := server.Client().Get(server.URL + "/sample")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || string(body) != "response" || (resp.ProtoMajor == 2) != h2 ||
				resp.Header.Get("Server-Timing") != "database;dur=1" || resp.Trailer.Get("X-Host") != "completed" {
				t.Fatalf("宿主字段丢失，协议 %s，正文 %q，响应头 %v，尾字段 %v，错误 %v", resp.Proto, body, resp.Header, resp.Trailer, err)
			}
		})
	}
}

// 撤销原响应或提交钩子失败时，不得把原实体的元数据带到替代响应。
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
			response := rec.Result()
			defer response.Body.Close()
			head := response.Header
			if rec.Code != http.StatusInternalServerError || head.Get("Content-Digest") != "" || head.Get("Content-Encoding") != "" || head.Get("Trailer") != "" || head.Get("Content-Length") == "999" {
				t.Fatalf("替代响应复用了原实体字段：状态=%d，头=%v", rec.Code, head)
			}
		})
	}
}
