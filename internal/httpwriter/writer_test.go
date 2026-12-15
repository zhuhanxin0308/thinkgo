package httpwriter

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBodylessWriterPreservesProtocolRefusal(t *testing.T) {
	for _, status := range []int{http.StatusSwitchingProtocols, http.StatusNoContent, http.StatusResetContent, http.StatusNotModified} {
		if AllowsBody(status) {
			t.Errorf("状态 %d 不能写入正文", status)
		}
	}
	for _, status := range []int{http.StatusOK, http.StatusPartialContent, http.StatusNotAcceptable, http.StatusInternalServerError} {
		if !AllowsBody(status) {
			t.Errorf("状态 %d 允许携带正文", status)
		}
	}
	writer := BodylessWriter{}
	if n, err := writer.Write(nil); n != 0 || err != nil {
		t.Fatalf("空写入失败，字节=%d，错误=%v", n, err)
	}
	if n, err := writer.Write([]byte("正文")); n != 0 || !errors.Is(err, http.ErrBodyNotAllowed) || !IsOnlyWriteRefusal(err) {
		t.Fatalf("未保留拒写原因，字节=%d，错误=%v", n, err)
	}
}

type plainWriter struct{ http.ResponseWriter }
type transparentWriter struct{ http.ResponseWriter }

func (w transparentWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

type bridgeWriter struct{ http.ResponseWriter }

func (w bridgeWriter) FrameworkResponseWriter() http.ResponseWriter { return w.ResponseWriter }
func (w bridgeWriter) Unwrap() http.ResponseWriter                  { return nil }

type failingWriter struct {
	http.ResponseWriter
	failure error
	legacy  bool
}

func (w *failingWriter) FlushError() error { return w.failure }
func (w *failingWriter) Flush()            { w.legacy = true }

type cyclingWriter struct {
	http.ResponseWriter
	calls int
}

func (w *cyclingWriter) Unwrap() http.ResponseWriter {
	w.calls++
	return w
}

func TestFlushPreservesCapabilitiesAndFrameworkBoundary(t *testing.T) {
	for _, wrap := range []struct {
		name string
		wrap func(http.ResponseWriter) http.ResponseWriter
	}{
		{"direct", func(w http.ResponseWriter) http.ResponseWriter { return w }},
		{"transparent", func(w http.ResponseWriter) http.ResponseWriter { return transparentWriter{w} }},
		{"framework", func(w http.ResponseWriter) http.ResponseWriter { return bridgeWriter{w} }},
	} {
		t.Run(wrap.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			if err := Flush(wrap.wrap(recorder)); err != nil || !recorder.Flushed {
				t.Fatalf("刷新没有到达框架链后的传输层：err=%v flushed=%t", err, recorder.Flushed)
			}
		})
	}
	failure := errors.New("刷新失败")
	writer := &failingWriter{ResponseWriter: httptest.NewRecorder(), failure: failure}
	if err := Flush(writer); !errors.Is(err, failure) || writer.legacy {
		t.Fatalf("应优先使用带错误返回的刷新能力：err=%v legacy=%t", err, writer.legacy)
	}
}

func TestFlushRejectsUnsupportedAndCyclicWriters(t *testing.T) {
	cycle := &cyclingWriter{ResponseWriter: httptest.NewRecorder()}
	for _, writer := range []http.ResponseWriter{nil, plainWriter{httptest.NewRecorder()}, transparentWriter{}, cycle} {
		if err := Flush(writer); !errors.Is(err, http.ErrNotSupported) {
			t.Fatalf("无法安全找到刷新能力时必须停止：%T err=%v", writer, err)
		}
	}
	if cycle.calls > MaxLayers {
		t.Fatalf("循环包装器超过响应链边界：%d", cycle.calls)
	}
}
