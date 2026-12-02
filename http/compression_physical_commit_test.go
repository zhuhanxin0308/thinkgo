package http

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// 在真实网络上确认晚到的摘要既不能作为成功尾字段发出，也不能为压缩流补齐结尾。
func TestLateDigestTerminatesCompressedResponse(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		for _, operation := range []string{"write", "flush", "finish"} {
			name := map[bool]string{false: "HTTP1", true: "HTTP2"}[h2] + "/" + operation
			t.Run(name, func(t *testing.T) {
				app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": true, "min_size": 1})
				observed := make(chan error, 1)
				allowLate := make(chan struct{})
				_, err := mustHTTPRoute(t, app).Get("/stream", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if _, err := io.WriteString(w, "已经发送的分块"); err != nil {
						t.Error(err)
					}
					if err := http.NewResponseController(w).Flush(); err != nil {
						t.Error(err)
					}
					<-allowLate
					if operation == "write" {
						w.Header().Set("Repr-Digest", "sha-256=:fixture:")
					} else {
						w.Header().Set(http.TrailerPrefix+"Content-Digest", "sha-256=:fixture:")
					}
					var err error
					switch operation {
					case "write":
						_, err = io.WriteString(w, "不得再发送")
					case "flush":
						err = http.NewResponseController(w).Flush()
					}
					observed <- err
				}))
				if err != nil {
					t.Fatal(err)
				}
				server := httptest.NewUnstartedServer(newTestHTTPHandler(t, app))
				server.EnableHTTP2 = h2
				server.StartTLS()
				defer server.Close()
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/stream", nil)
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
				if err := <-observed; operation != "finish" && !errors.Is(err, ErrLateResponseDigest) {
					t.Errorf("业务调用未收到可识别的晚到摘要错误：%v", err)
				}
				if readErr == nil || response.Header.Get("Content-Encoding") != "gzip" || response.Trailer.Get("Content-Digest") != "" {
					t.Fatalf("客户端未观察到已编码响应中止：头=%v，尾=%v，读取错误=%v", response.Header, response.Trailer, readErr)
				}
			})
		}
	}
}

// 外层关闭不能让可回滚的内层提前执行提交钩子；同一条实际传输只协商一次。
func TestNestedCompressionSharesPhysicalCommit(t *testing.T) {
	const payload = "hello"
	const minSize = 64 << 10
	for _, rollback := range []bool{false, true} {
		t.Run(map[bool]string{false: "406", true: "rollback"}[rollback], func(t *testing.T) {
			var calls atomic.Int32
			app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": true, "min_size": minSize})
			_, err := mustHTTPRoute(t, app).Get("/nested", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := w.(interface {
					BeforeCommit(func(http.Header) error) error
				}).BeforeCommit(func(h http.Header) error {
					calls.Add(1)
					h.Set("Content-Digest", "sha-256=:fixture:")
					return nil
				}); err != nil {
					t.Error(err)
				}
				if rollback {
					// 直接写 map 保留非规范拼写，回滚时仍应清除原表示摘要。
					w.Header()["content-digest"] = []string{"sha-256=:old:"}
				}
				outer := NewCompressionResponseWriter(reviewTransparentWriter{w}, r, 1, nil)
				if _, err := io.WriteString(outer, payload); err != nil {
					t.Error(err)
				}
				if err := outer.Close(); err != nil {
					t.Error(err)
				}
				if rollback {
					panic("替换尚未提交的业务响应")
				}
			}))
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(newTestHTTPHandler(t, app))
			defer server.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/nested", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Accept-Encoding", "gzip, identity;q=0")
			response, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			if rollback {
				if calls.Load() != 0 || response.StatusCode != http.StatusInternalServerError || response.Header.Get("Content-Digest") != "" {
					t.Fatalf("回滚没有还原提交状态：调用=%d，状态=%d，头=%v", calls.Load(), response.StatusCode, response.Header)
				}
			} else if calls.Load() != 1 || response.StatusCode != http.StatusNotAcceptable || len(body) != 0 || response.Header.Get("Content-Encoding") != "" {
				t.Fatalf("嵌套协商未保留空 406：调用=%d，状态=%d，实体长度=%d", calls.Load(), response.StatusCode, len(body))
			}
		})
	}
}

// 无实体状态拒绝写入属于调用方可见的协议错误，正确的缓存验证响应仍然完整。
func TestCompressionCompletesBodylessStatusAfterRejectedWrite(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": true, "min_size": 1})
	writeResult := make(chan error, 1)
	_, err := mustHTTPRoute(t, app).Get("/cached", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("ETag", `"cached"`)
		w.WriteHeader(http.StatusNotModified)
		_, err := io.WriteString(w, "已被协议拒绝的实体")
		writeResult <- err
	}))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(newTestHTTPHandler(t, app))
	defer server.Close()
	response, err := server.Client().Get(server.URL + "/cached")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if !errors.Is(<-writeResult, http.ErrBodyNotAllowed) || err != nil || len(body) != 0 ||
		response.StatusCode != http.StatusNotModified || response.Header.Get("ETag") != `"cached"` {
		t.Fatalf("缓存响应被损坏：状态=%d，实体=%q，头=%v，错误=%v", response.StatusCode, body, response.Header, err)
	}
}
