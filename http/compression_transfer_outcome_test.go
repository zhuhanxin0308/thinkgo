package http

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 记录写截止时间，验证相同的系统时钟刻度下也能触发同步中止。
type digestDeadlineRecorder struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (w *digestDeadlineRecorder) SetWriteDeadline(deadline time.Time) error {
	w.deadline = deadline
	return nil
}

func TestStandaloneLateDigestSetsAlreadyExpiredDeadline(t *testing.T) {
	recorder := &digestDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	writer := NewCompressionResponseWriter(recorder, req, 1, nil)
	if _, err := io.WriteString(writer, "已发送的字节"); err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	writer.Header().Set(http.TrailerPrefix+"Content-Digest", "sha-256=:fixture:")
	if err := writer.Close(); !errors.Is(err, ErrLateResponseDigest) {
		t.Fatalf("关闭未报告晚摘要：%v", err)
	}
	if recorder.deadline.IsZero() || !recorder.deadline.Before(before) {
		t.Fatalf("截止时间必须非零且在进入关闭前就已过期：开始=%v，截止=%v", before, recorder.deadline)
	}
}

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

// 公开写入器的失败由调用方处理后，宿主仍须中止已部分送达的响应。
func TestPublicWriterTransportErrorInterruptsHost(t *testing.T) {
	t.Run("direct", func(t *testing.T) { verifyPublicTransportFailure(t, false) })
	t.Run("nested", func(t *testing.T) { verifyPublicTransportFailure(t, true) })
}

type transparentPartialWriter struct{ partialFailurePageWriter }

func (w transparentPartialWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// 业务对已经正常关闭的内层写入，不得把完整的网络响应标记为失败。
func TestClosedInnerWriterKeepsSuccessfulTransfer(t *testing.T) {
	tracker := newStatusTrackingResponseWriter(httptest.NewRecorder())
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	inner := NewCompressionResponseWriter(tracker, req, 1, nil)
	if _, err := io.WriteString(inner, "已完整写出的正文"); err != nil {
		t.Fatal(err)
	}
	if err := inner.Close(); err != nil {
		t.Fatal(err)
	}
	outer := NewCompressionResponseWriter(reviewTransparentWriter{inner}, req, 1, nil)
	if _, err := io.WriteString(outer, "越界写入"); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("关闭边界错误缺失：%v", err)
	}
	if err := tracker.finalTransportError(); err != nil {
		t.Fatalf("已完整送达的正文被中止：%v", err)
	}
}

func verifyPublicTransportFailure(t *testing.T, nested bool) {
	for _, tc := range []struct {
		coding string
		h2     bool
	}{{"identity", false}, {"gzip", false}, {"identity", true}, {"gzip", true}} {
		t.Run(map[bool]string{false: "HTTP1", true: "HTTP2"}[tc.h2]+"/"+tc.coding, func(t *testing.T) {
			reported := make(chan error, 1)
			app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": nested, "min_size": 1})
			_, err := mustHTTPRoute(t, app).Get("/partial", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if nested {
					w = transparentPartialWriter{partialFailurePageWriter{w}}
				}
				writer := NewCompressionResponseWriter(w, r, 1, nil)
				_, writeErr := io.WriteString(writer, "业务正文")
				reported <- errors.Join(writeErr, writer.Close())
			}))
			if err != nil {
				t.Fatal(err)
			}
			handler := newTestHTTPHandler(t, app)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !nested {
					w = partialFailurePageWriter{w}
				}
				handler.ServeHTTP(w, r)
			}))
			server.EnableHTTP2 = tc.h2
			server.StartTLS()
			defer server.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/partial", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Accept-Encoding", tc.coding)
			resp, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, readErr := io.ReadAll(resp.Body)
			if writeErr := <-reported; !errors.Is(writeErr, io.ErrUnexpectedEOF) || readErr == nil || len(body) == 0 || (resp.ProtoMajor == 2) != tc.h2 {
				t.Fatalf("截短的公开响应必须中止：已读=%d，业务=%v，客户端=%v", len(body), writeErr, readErr)
			}
		})
	}
}

// 公开包装器即使在物理提交后才安装，也必须沿用线上已确定的 identity 编码。
func TestPublicCompressionRespectsAlreadyCommittedIdentity(t *testing.T) {
	recorder := httptest.NewRecorder()
	tracker := newStatusTrackingResponseWriter(recorder)
	const prefix = "已发出的前缀"
	const suffix = "继续输出的正文"
	if _, err := io.WriteString(tracker, prefix); err != nil {
		t.Fatal(err)
	}
	if err := tracker.FlushError(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	writer := NewCompressionResponseWriter(reviewTransparentWriter{tracker}, req, 1, nil)
	if _, err := io.WriteString(writer, suffix); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if got := recorder.Body.String(); got != prefix+suffix || recorder.Result().Header.Get("Content-Encoding") != "" {
		t.Fatalf("已提交的原表示被改变：实体=%q，头=%v", got, recorder.Result().Header)
	}
}

// 在运行提交钩子时，业务调用 Abort 不能截断外部仍在写入的同一条 gzip 流。
func TestCommitHookCannotAbortOwningCompressor(t *testing.T) {
	recorder := httptest.NewRecorder()
	tracker := newStatusTrackingResponseWriter(recorder)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	writer := NewCompressionResponseWriter(tracker, req, 1, nil)
	if err := tracker.BeforeCommit(func(http.Header) error {
		writer.Abort()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const first, last = "首块", "末块"
	if _, err := io.WriteString(writer, first); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, last); err != nil {
		t.Fatalf("钩子中止了尚未完成的响应：%v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	reader, err := gzip.NewReader(recorder.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	body, err := io.ReadAll(reader)
	if err != nil || string(body) != first+last {
		t.Fatalf("gzip 正文或尾部损坏：正文=%q，错误=%v", body, err)
	}
}

// 原编码和验证信息可以通过 Header 映射直接设置，字段名大小写不能改变协商。
func TestCompressionNegotiatesNoncanonicalVerifiedCoding(t *testing.T) {
	var encoded bytes.Buffer
	compressor := gzip.NewWriter(&encoded)
	if _, err := io.WriteString(compressor, "已编码的原表示"); err != nil {
		t.Fatal(err)
	}
	if err := compressor.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(encoded.Bytes())
	digest := "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
	for _, accept := range []string{"gzip, identity;q=0", "br, identity;q=0"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Accept-Encoding", accept)
		writer := NewCompressionResponseWriter(rec, req, 1, nil)
		writer.Header()["content-encoding"] = []string{"gzip"}
		writer.Header()["content-digest"] = []string{digest}
		writer.Header()["trailer"] = []string{"Repr-Digest"}
		if _, err := writer.Write(encoded.Bytes()); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		if accept == "gzip, identity;q=0" {
			if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), encoded.Bytes()) {
				t.Fatalf("客户端接受的原表示被替换：状态=%d，长度=%d", rec.Code, rec.Body.Len())
			}
			continue
		}
		if rec.Code != http.StatusNotAcceptable || rec.Body.Len() != 0 {
			t.Fatalf("拒绝响应应无实体：状态=%d，实体长度=%d", rec.Code, rec.Body.Len())
		}
		for name := range rec.Result().Header {
			if strings.EqualFold(name, "Trailer") || strings.EqualFold(name, "Content-Encoding") || strings.EqualFold(name, "Content-Digest") {
				t.Fatalf("空 406 仍携带原表示字段：%v", rec.Result().Header)
			}
		}
	}
}

// 内层仍在缓冲时，对公开外层的重置也应撤销整条链的状态和实体。
func TestNestedCompressionResetUsesPhysicalBoundary(t *testing.T) {
	const original, replacement = "初稿", "定稿"
	rec := httptest.NewRecorder()
	tracker := newStatusTrackingResponseWriter(rec)
	inner := NewCompressionResponseWriter(tracker, nil, len(original)+len(replacement)+1, nil)
	outer := NewCompressionResponseWriter(reviewSliceWriter{ResponseWriter: reviewSliceWriter{ResponseWriter: inner}}, nil, 1, nil)
	outer.WriteHeader(http.StatusCreated)
	if _, err := io.WriteString(outer, original); err != nil {
		t.Fatal(err)
	}
	if tracker.Written() || !outer.ResetUncommitted() {
		t.Fatal("尚未物理提交的初稿无法撤回")
	}
	outer.WriteHeader(http.StatusAccepted)
	if _, err := io.WriteString(outer, replacement); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(outer.Close(), inner.Close()); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusAccepted || rec.Body.String() != replacement || outer.ResetUncommitted() {
		t.Fatalf("重置后的最终响应错误：%d %q", rec.Code, rec.Body.String())
	}
}

// 同一物理响应的两个同级包装器不能交错发送编码字节与原字节，已缓冲的兄弟也须被拒绝。
func TestSiblingCannotAppendToCommittedCompression(t *testing.T) {
	const original, sibling = "原始响应", "不应混入的原字节"
	for _, mode := range []string{"write", "write-after-close", "flush-buffer", "close-buffer"} {
		t.Run(mode, func(t *testing.T) {
			rec := httptest.NewRecorder()
			tracker := newStatusTrackingResponseWriter(rec)
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Accept-Encoding", "gzip")
			owner := NewCompressionResponseWriter(tracker, req, 1, nil)
			makeSibling := func() *CompressionResponseWriter {
				return NewCompressionResponseWriter(reviewTransparentWriter{tracker}, req, len(sibling)+1, nil)
			}
			var other *CompressionResponseWriter
			if mode == "flush-buffer" || mode == "close-buffer" {
				other = makeSibling()
				if _, err := io.WriteString(other, sibling); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := io.WriteString(owner, original); err != nil {
				t.Fatal(err)
			}
			if err := owner.FlushError(); err != nil {
				t.Fatal(err)
			}
			if mode == "write-after-close" {
				if err := owner.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if other == nil {
				other = makeSibling()
			}
			var err error
			switch mode {
			case "flush-buffer":
				err = other.FlushError()
			case "close-buffer":
				err = other.Close()
			default:
				_, err = io.WriteString(other, sibling)
			}
			if !errors.Is(err, ErrResponseBoundaryCrossed) {
				t.Fatalf("同级包装器未报告已提交的编码边界：%v", err)
			}
			if err := owner.Close(); err != nil {
				t.Fatal(err)
			}
			reader, err := gzip.NewReader(rec.Body)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			body, err := io.ReadAll(reader)
			if err != nil || string(body) != original {
				t.Fatalf("原编码流被混写：正文=%q，错误=%v", body, err)
			}
		})
	}
}

// 中间件可以先关闭自己的压缩器，上层业务随后才设置尾字段。最终的空 406 不能携带原摘要。
func TestPublicRejectedDigestAfterCompressorClose(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": false})
	_, err := mustHTTPRoute(t, app).Get("/rejected", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writer := NewCompressionResponseWriter(w, r, 1, nil)
		writer.Header().Set("Content-Digest", "sha-256=:original:")
		if _, err := io.WriteString(writer, "原表示"); err != nil {
			t.Error(err)
		}
		if err := writer.Close(); err != nil {
			t.Error(err)
		}
		w.Header().Set(http.TrailerPrefix+"Content-Digest", "sha-256=:original:")
	}))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(newTestHTTPHandler(t, app))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/rejected", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", "gzip, identity;q=0")
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusNotAcceptable || len(body) != 0 || resp.Trailer.Get("Content-Digest") != "" {
		t.Fatalf("拒绝表示的响应无效：状态=%d，正文=%q，尾字段=%v，错误=%v", resp.StatusCode, body, resp.Trailer, err)
	}
}

// 压缩流结束和 HTTP 传输结束之间仍可声明尾字段，再次关闭必须向调用方报告原摘要失效。
func TestStandaloneLateDigestAfterCompressorClose(t *testing.T) {
	for _, operation := range []string{"close", "nested-write", "nested-flush"} {
		t.Run(operation, func(t *testing.T) { verifyClosedOwnerLateDigest(t, operation) })
	}
}

func verifyClosedOwnerLateDigest(t *testing.T, operation string) {
	for _, h2 := range []bool{false, true} {
		t.Run(map[bool]string{false: "HTTP1", true: "HTTP2"}[h2], func(t *testing.T) {
			reported := make(chan error, 1)
			allowLate := make(chan struct{})
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writer := NewCompressionResponseWriter(w, r, 1, nil)
				outer := writer
				if operation != "close" {
					outer = NewCompressionResponseWriter(writer, r, 1, nil)
				}
				if _, err := io.WriteString(outer, "原表示"); err != nil {
					t.Error(err)
				}
				if err := writer.Close(); err != nil {
					t.Error(err)
				}
				if err := http.NewResponseController(w).Flush(); err != nil {
					t.Error(err)
				}
				<-allowLate
				w.Header().Set(http.TrailerPrefix+"Repr-Digest", "sha-256=:original:")
				switch operation {
				case "nested-write":
					_, err := io.WriteString(outer, "不得再写入")
					reported <- err
				case "nested-flush":
					reported <- outer.FlushError()
				default:
					reported <- writer.Close()
				}
			}))
			server.EnableHTTP2 = h2
			server.StartTLS()
			defer server.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Accept-Encoding", "gzip")
			resp, err := server.Client().Do(req)
			close(allowLate)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			_, readErr := io.ReadAll(resp.Body)
			operationErr := <-reported
			if !errors.Is(operationErr, ErrLateResponseDigest) || operation != "close" && !errors.Is(operationErr, io.ErrClosedPipe) ||
				readErr == nil || resp.Trailer.Get("Repr-Digest") != "" {
				t.Fatalf("晚到摘要未中止传输：业务=%v，读取=%v，尾字段=%v", operationErr, readErr, resp.Trailer)
			}
		})
	}
}
