package context

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// chunkPlainWriter 刻意只暴露基础写入能力，用于验证可选刷新不会成为发送前提。
type chunkPlainWriter struct{ recorder *httptest.ResponseRecorder }

func (w *chunkPlainWriter) Header() http.Header         { return w.recorder.Header() }
func (w *chunkPlainWriter) WriteHeader(status int)      { w.recorder.WriteHeader(status) }
func (w *chunkPlainWriter) Write(p []byte) (int, error) { return w.recorder.Write(p) }

type chunkErrorFlusher struct {
	*chunkPlainWriter
	failure error
	flushes int
}

func (w *chunkErrorFlusher) FlushError() error {
	w.flushes++
	return w.failure
}

type chunkBothFlusher struct{ *chunkErrorFlusher }

func (w *chunkBothFlusher) Flush() { _ = w.FlushError() }

type chunkWrappedWriter struct{ http.ResponseWriter }

func (w *chunkWrappedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func TestChunkPreservesFlushErrorsAndStopsWriting(t *testing.T) {
	failure := errors.New("网络刷新失败")
	for _, kind := range []string{"error-only", "both", "wrapped"} {
		t.Run(kind, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			flusher := &chunkErrorFlusher{chunkPlainWriter: &chunkPlainWriter{recorder}, failure: failure}
			var writer http.ResponseWriter = flusher
			if kind == "both" {
				writer = &chunkBothFlusher{flusher}
			} else if kind == "wrapped" {
				writer = &chunkWrappedWriter{flusher}
			}
			err := NewResponse().Chunk([][]byte{[]byte("first"), []byte("second")}).Send(writer)
			if !errors.Is(err, failure) || !IsResponseTransmissionError(err) || flusher.flushes != 1 || recorder.Body.String() != "first" {
				t.Fatalf("首次刷新失败应停止后续分块并保留错误：err=%v flushes=%d body=%q", err, flusher.flushes, recorder.Body.String())
			}
		})
	}
}

func TestChunkDoesNotRequireFlushSupport(t *testing.T) {
	recorder := httptest.NewRecorder()
	if err := NewResponse().Chunk([][]byte{[]byte("one"), []byte("two")}).Send(&chunkPlainWriter{recorder}); err != nil || recorder.Body.String() != "onetwo" {
		t.Fatalf("基础写入器仍应支持分块正文：err=%v body=%q", err, recorder.Body.String())
	}
	declined := &chunkErrorFlusher{chunkPlainWriter: &chunkPlainWriter{httptest.NewRecorder()}, failure: http.ErrNotSupported}
	if err := NewResponse().Chunk([][]byte{[]byte("one"), []byte("two")}).Send(declined); err != nil || declined.flushes != 2 || declined.recorder.Body.String() != "onetwo" {
		t.Fatalf("纯可选能力拒绝不能变成传输失败：err=%v flushes=%d", err, declined.flushes)
	}
}
