package http

import (
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// 公开构造器包装框架提供的写入器时，也必须先执行已有提交钩子再选择内容编码。
func TestPublicCompressionWriterHonorsUnderlyingDigestHook(t *testing.T) {
	const payload = "公开构造器需要保留的业务正文"
	sum := sha256.Sum256([]byte(payload))
	digest := "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
	app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": false})
	_, err := mustHTTPRoute(t, app).Get("/public-writer", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		registrar := w.(interface {
			BeforeCommit(func(http.Header) error) error
		})
		if err := registrar.BeforeCommit(func(header http.Header) error {
			header.Set("Content-Digest", digest)
			return nil
		}); err != nil {
			t.Error(err)
			return
		}
		writer := NewCompressionResponseWriter(w, r, 1, nil)
		if _, err := io.WriteString(writer, payload); err != nil {
			t.Error(err)
		}
		if err := writer.Close(); err != nil {
			t.Error(err)
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(newTestHTTPHandler(t, app))
	defer server.Close()
	for _, accept := range []string{"gzip", "gzip, identity;q=0"} {
		t.Run(accept, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/public-writer", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Accept-Encoding", accept)
			response, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			if accept == "gzip" {
				if response.StatusCode != http.StatusOK || response.Header.Get("Content-Encoding") != "" ||
					response.Header.Get("Content-Digest") != digest || string(body) != payload {
					t.Fatalf("公开构造器未保留摘要的原字节：状态=%d，编码=%q，摘要=%q，字节数=%d", response.StatusCode,
						response.Header.Get("Content-Encoding"), response.Header.Get("Content-Digest"), len(body))
				}
				return
			}
			if response.StatusCode != http.StatusNotAcceptable || len(body) != 0 || response.Header.Get("Content-Digest") != "" {
				t.Fatalf("禁止原编码时应返回无实体406：状态=%d，摘要=%q，字节数=%d", response.StatusCode,
					response.Header.Get("Content-Digest"), len(body))
			}
		})
	}
}

type digestFlushObserver struct {
	reviewTransparentWriter
	flushed bool
}

func (w *digestFlushObserver) FlushError() error {
	w.flushed = true
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// 公开写入器可透过不可比较的值类型找到框架钩子，实际刷新仍须经过业务包装器。
func TestPublicCompressionDigestHookPreservesFlushWrappers(t *testing.T) {
	const payload = "流式业务正文"
	rec := httptest.NewRecorder()
	status := newStatusTrackingResponseWriter(rec)
	if err := status.BeforeCommit(func(header http.Header) error {
		header.Set("Trailer", "Repr-Digest")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	observer := &digestFlushObserver{reviewTransparentWriter: reviewTransparentWriter{status}}
	inner := reviewSliceWriter{ResponseWriter: observer}
	outer := reviewSliceWriter{ResponseWriter: inner}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept-Encoding", "gzip, identity;q=0")
	writer := NewCompressionResponseWriter(outer, req, len(payload)+1, nil)
	if _, err := io.WriteString(writer, payload); err != nil {
		t.Fatal(err)
	}
	if err := writer.FlushError(); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if !observer.flushed || !rec.Flushed || rec.Code != http.StatusNotAcceptable || rec.Body.Len() != 0 {
		t.Fatalf("压缩协商或包装器刷新被绕过：外层刷新=%t，底层刷新=%t，状态=%d，正文=%q", observer.flushed, rec.Flushed, rec.Code, rec.Body.Bytes())
	}
}

// 透明链出现循环时，仍按普通写入器提交当前响应，且遍历次数有界。
func TestPublicCompressionDigestHookBoundsCyclicWrappers(t *testing.T) {
	const payload = "循环包装器的业务正文"
	rec := httptest.NewRecorder()
	probe := &boundedTraversalProbe{ResponseWriter: rec}
	writer := NewCompressionResponseWriter(probe, nil, 1, nil)
	if _, err := io.WriteString(writer, payload); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if probe.calls > maxWriterObservationLayers || rec.Body.String() != payload {
		t.Fatalf("遍历超过界限或正文有误：次数=%d，正文=%q", probe.calls, rec.Body.String())
	}
}

// 框架可在原始 GET 上启用有效 HEAD，最终协商应保留其表示摘要和无正文语义。
func TestPublicCompressionDigestHookHonorsUnderlyingHEAD(t *testing.T) {
	rec := httptest.NewRecorder()
	status := newStatusTrackingResponseWriter(rec)
	status.SuppressBody(true)
	const payload = "等价 GET 的业务正文"
	sum := sha256.Sum256([]byte(payload))
	digest := "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
	if err := status.BeforeCommit(func(header http.Header) error {
		header.Set("Repr-Digest", digest)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept-Encoding", "gzip, identity;q=0")
	writer := NewCompressionResponseWriter(reviewTransparentWriter{status}, req, 1, nil)
	if _, err := io.WriteString(writer, payload); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 || rec.Result().Header.Get("Repr-Digest") != digest || rec.Result().Header.Get("Content-Encoding") != "" {
		t.Fatalf("有效 HEAD 的状态或表示元数据有误：状态=%d，头=%v，正文=%q", rec.Code, rec.Result().Header, rec.Body.Bytes())
	}
}
