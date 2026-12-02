package http

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// 该业务包装器只提供标准写入与可返回错误的刷新，不公开实现细节。
type delegatedCommitWriter struct{ http.ResponseWriter }

func (w delegatedCommitWriter) FlushError() error {
	return http.NewResponseController(w.ResponseWriter).Flush()
}

type commitPageTransport struct {
	*httptest.ResponseRecorder
	writeError error
	short      bool
}

func (w *commitPageTransport) Write(body []byte) (int, error) {
	if w.writeError != nil || w.short {
		return 0, w.writeError
	}
	return w.ResponseRecorder.Write(body)
}

// 完整失败页与截短失败页必须有不同的收尾结果，即使业务与传输使用同一错误值。
func TestDelegatedBufferedCommitOutcome(t *testing.T) {
	for _, coding := range []string{"identity", "gzip", "deflate", "br", "zstd"} {
		for _, tc := range []struct {
			name  string
			err   error
			short bool
			want  error
		}{
			{"完整", nil, false, nil},
			{"同值错误", http.ErrNotSupported, false, http.ErrNotSupported},
			{"短写", nil, true, io.ErrShortWrite},
		} {
			t.Run(coding+"/"+tc.name, func(t *testing.T) {
				transport := &commitPageTransport{httptest.NewRecorder(), tc.err, tc.short}
				tracker := newStatusTrackingResponseWriter(transport)
				if err := tracker.BeforeCommit(func(http.Header) error { return http.ErrNotSupported }); err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(http.MethodGet, "/", nil)
				if coding != "identity" {
					req.Header.Set("Accept-Encoding", coding+", identity;q=0")
				}
				const body = "应被丢弃的缓冲"
				writer := NewCompressionResponseWriter(delegatedCommitWriter{tracker}, req, len(body)+1, nil)
				if _, err := io.WriteString(writer, body); err != nil {
					t.Fatal(err)
				}
				if err := writer.FlushError(); !errors.Is(err, http.ErrNotSupported) || tc.want != nil && !errors.Is(err, tc.want) {
					t.Fatalf("刷新错误遗漏原始原因：%v", err)
				}
				if err := writer.Close(); !errors.Is(err, tc.want) {
					t.Fatalf("关闭结果错误：%v，期望 %v", err, tc.want)
				}
				if tc.want == nil && (transport.Code != http.StatusInternalServerError || transport.Body.String() != http.StatusText(http.StatusInternalServerError)) {
					t.Fatalf("失败页未完整送达：%d %q", transport.Code, transport.Body.String())
				}
			})
		}
	}
}

// 已转交当前提交钩子的响应不可重入，失败或成功均只允许一条最终输出。
func TestCommitHookRejectsReentrantOutput(t *testing.T) {
	recorder := httptest.NewRecorder()
	transport := &flusherHijackerCapabilityWriter{
		optionalCapabilityWriter: &optionalCapabilityWriter{ResponseRecorder: recorder},
		err:                      errors.New("不应抵达底层劫持"),
	}
	tracker := newStatusTrackingResponseWriter(transport)
	writer := NewCompressionResponseWriter(tracker, nil, 1, nil)
	failure := &testCommitFailure{status: http.StatusConflict}
	if err := tracker.BeforeCommit(func(http.Header) error {
		if _, err := io.WriteString(writer, "不能提前输出"); !errors.Is(err, ErrResponseBoundaryCrossed) {
			t.Errorf("提交钩子内重入写返回 %v", err)
		}
		if err := writer.FlushError(); !errors.Is(err, ErrResponseBoundaryCrossed) {
			t.Errorf("提交钩子内重入刷新返回 %v", err)
		}
		if _, _, err := tracker.Hijack(); !errors.Is(err, ErrResponseBoundaryCrossed) {
			t.Errorf("提交钩子内移交连接返回 %v", err)
		}
		return failure
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(writer, "业务实体"); !errors.Is(err, failure) {
		t.Fatalf("外层写入遗漏提交错误：%v", err)
	}
	if err := writer.Close(); err != nil || recorder.Code != http.StatusConflict || recorder.Body.String() != http.StatusText(http.StatusConflict) {
		t.Fatalf("完整 409 收尾错误：%d %q %v", recorder.Code, recorder.Body.String(), err)
	}
}
