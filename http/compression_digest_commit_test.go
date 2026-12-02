package http

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 提交钩子和预留尾字段都能在编码决定前声明业务摘要。
func TestCompressionNegotiatesDigestAtFinalCommit(t *testing.T) {
	const payload = "需要逐字节验证的业务正文"
	sum := sha256.Sum256([]byte(payload))
	digest := "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
	for _, scenario := range []struct {
		name       string
		beforeHook bool
		threshold  int
		flush      bool
	}{
		{"提交钩子与阈值写入", true, 1, false},
		{"提交钩子与缓冲关闭", true, len(payload) + 1, false},
		{"提交钩子与刷新", true, len(payload) + 1, true},
		{"预留摘要尾字段", false, 1, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": true, "min_size": scenario.threshold})
			_, err := mustHTTPRoute(t, app).Get("/verified", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Vary", "Origin")
				if scenario.beforeHook {
					registrar := w.(interface {
						BeforeCommit(func(http.Header) error) error
					})
					if err := registrar.BeforeCommit(func(header http.Header) error {
						header.Set("Content-Digest", digest)
						header.Set("Repr-Digest", digest)
						return nil
					}); err != nil {
						t.Error(err)
						return
					}
				} else {
					w.Header()[http.TrailerPrefix+"Content-Digest"] = nil
				}
				if _, err := io.WriteString(w, payload); err != nil {
					t.Error(err)
					return
				}
				if scenario.flush {
					if err := http.NewResponseController(w).Flush(); err != nil {
						t.Error(err)
						return
					}
				}
				if !scenario.beforeHook {
					w.Header().Set(http.TrailerPrefix+"Content-Digest", digest)
				}
			}))
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(newTestHTTPHandler(t, app))
			defer server.Close()
			for _, accept := range []string{"gzip", "gzip, identity;q=0"} {
				t.Run(accept, func(t *testing.T) {
					req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/verified", nil)
					if err != nil {
						t.Fatal(err)
					}
					req.Header.Set("Accept-Encoding", accept)
					res, err := server.Client().Do(req)
					if err != nil {
						t.Fatal(err)
					}
					defer res.Body.Close()
					body, err := io.ReadAll(res.Body)
					if err != nil {
						t.Fatal(err)
					}
					vary := strings.Join(res.Header.Values("Vary"), ",")
					if !headerTokenContains(vary, "Accept-Encoding") || !headerTokenContains(vary, "Origin") {
						t.Errorf("缓存必须按业务和编码协商区分响应：Vary=%q", vary)
					}
					if accept == "gzip" {
						value := res.Trailer.Get("Content-Digest")
						if scenario.beforeHook {
							value = res.Header.Get("Content-Digest")
							if got := res.Header.Get("Repr-Digest"); got != digest {
								t.Errorf("表示摘要=%q，期望 %q", got, digest)
							}
						}
						if res.StatusCode != http.StatusOK || res.Header.Get("Content-Encoding") != "" || string(body) != payload || value != digest {
							t.Fatalf("未保留原编码、字节或摘要：状态=%d，头=%v，尾=%v，正文=%q", res.StatusCode, res.Header, res.Trailer, body)
						}
						return
					}
					if res.StatusCode != http.StatusNotAcceptable || len(body) != 0 || res.Header.Get("Content-Encoding") != "" ||
						res.Header.Get("Content-Digest") != "" || res.Header.Get("Repr-Digest") != "" || res.Trailer.Get("Content-Digest") != "" {
						t.Fatalf("无法接受原表示时应返回无实体、无原摘要的 406：状态=%d，头=%v，尾=%v，正文=%q", res.StatusCode, res.Header, res.Trailer, body)
					}
				})
			}
		})
	}
}

// 钩子拒绝提交时，已缓冲的业务实体不能让完整的失败响应被当成损坏的压缩流。
func TestCompressionDigestHookFailureDiscardsBufferedBody(t *testing.T) {
	for _, flush := range []bool{false, true} {
		failure := &testCommitFailure{status: http.StatusConflict}
		rec := httptest.NewRecorder()
		status := newStatusTrackingResponseWriter(rec)
		if err := status.BeforeCommit(func(header http.Header) error {
			header.Set("Content-Digest", "sha-256=:fixture:")
			return failure
		}); err != nil {
			t.Fatal(err)
		}
		const payload = "未提交的业务内容"
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Accept-Encoding", "gzip, identity;q=0")
		writer := NewCompressionResponseWriter(status, req, len(payload)+1, nil)
		writer.bodyPolicy = status
		if _, err := io.WriteString(writer, payload); err != nil {
			t.Fatal(err)
		}
		if flush && !errors.Is(writer.FlushError(), failure) {
			t.Fatal("刷新时应能观察已发生的提交错误")
		}
		if err := writer.Close(); err != nil {
			t.Fatalf("完整的提交失败响应被误判为传输损坏：%v", err)
		}
		if !errors.Is(status.CommitError(), failure) || rec.Code != failure.status ||
			rec.Body.String() != http.StatusText(failure.status) || rec.Result().Header.Get("Content-Digest") != "" {
			t.Fatalf("提交失败响应丢失或泄露了原表示：状态=%d，头=%v，正文=%q", rec.Code, rec.Result().Header, rec.Body.String())
		}
	}
}
