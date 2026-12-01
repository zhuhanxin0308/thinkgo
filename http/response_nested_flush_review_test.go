package http

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

type reviewTransparentWriter struct{ http.ResponseWriter }

func (w reviewTransparentWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

type boundedTraversalProbe struct {
	http.ResponseWriter
	calls int
}

func (w *boundedTraversalProbe) Unwrap() http.ResponseWriter {
	w.calls++
	// 在现有框架层数上限之后主动停止，让旧实现也能返回明确的回归断言。
	const probeStop = 32
	if w.calls == probeStop {
		return nil
	}
	return w
}

func TestWriterCapabilityDiscoveryBoundsTransparentCycles(t *testing.T) {
	const existingWriterLayerLimit = 16
	transport := &boundedTraversalProbe{ResponseWriter: httptest.NewRecorder()}
	writer := adaptResponseWriterCapabilities(newStatusTrackingResponseWriter(transport), transport)
	if _, flush := writer.(http.Flusher); flush || transport.calls > existingWriterLayerLimit {
		t.Fatalf("能力探测必须有界且不能执行刷新：flush=%t unwrap=%d", flush, transport.calls)
	}
	transport.calls = 0
	if err := http.NewResponseController(writer).Flush(); !errors.Is(err, http.ErrNotSupported) || transport.calls > existingWriterLayerLimit {
		t.Fatalf("标准控制器不得穿透不支持刷新的外观进入循环：err=%v unwrap=%d", err, transport.calls)
	}
}

// 包装器可合法使用值接收者与切片状态，框架不能假定接口的动态类型可比较。
type reviewSliceWriter struct {
	http.ResponseWriter
	state []byte
}

func (w reviewSliceWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func TestCompressionFlushAcceptsUncomparableTransparentWriters(t *testing.T) {
	recorder := httptest.NewRecorder()
	inner := reviewSliceWriter{ResponseWriter: recorder, state: []byte("inner")}
	outer := reviewSliceWriter{ResponseWriter: inner, state: []byte("outer")}
	writer := NewCompressionResponseWriter(outer, httptest.NewRequest(http.MethodGet, "/", nil), 1024, nil)
	defer writer.Abort()
	if err := writer.FlushError(); err != nil || !recorder.Flushed {
		t.Fatalf("合法透明包装应保留刷新行为：err=%v flushed=%t", err, recorder.Flushed)
	}
}

func TestTransparentWriterHelpersAcceptUncomparableValues(t *testing.T) {
	recorder := httptest.NewRecorder()
	status := newStatusTrackingResponseWriter(recorder)
	inner := reviewSliceWriter{ResponseWriter: status, state: []byte("inner")}
	outer := reviewSliceWriter{ResponseWriter: inner, state: []byte("outer")}
	if !resetUncommittedThrough(outer) {
		t.Fatal("透明包装遮挡了未提交响应的重置能力")
	}
	failure := &testCommitFailure{status: http.StatusConflict}
	if err := beforeCommitThrough(outer, func(http.Header) error { return failure }); err != nil {
		t.Fatal(err)
	}
	outer.WriteHeader(http.StatusAccepted)
	if code := statusThrough(outer); code != http.StatusConflict || !errors.Is(commitErrorThrough(outer), failure) {
		t.Fatalf("透明包装遮挡了真实提交结果：status=%d err=%v", code, commitErrorThrough(outer))
	}
	if err := pushThroughResponseWriter(outer, "/asset", nil); !errors.Is(err, http.ErrNotSupported) {
		t.Fatalf("底层未实现推送时应保留不支持结果：%v", err)
	}
}

// 外层宿主中间件只暴露 Unwrap 时，分块刷新仍需先提交框架缓冲的状态及响应头。
func TestChunkFlushThroughTransparentTransportPreservesStatus(t *testing.T) {
	for _, layers := range []int{1, 17} {
		t.Run(strconv.Itoa(layers), func(t *testing.T) { testChunkThroughTransparentLayers(t, layers) })
	}
}

func testChunkThroughTransparentLayers(t *testing.T, layers int) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": true, "min_size": 1024})
	hooks := 0
	mustHTTPMiddleware(t, app).Pipe(func(request *fwcontext.Request, _ func(*fwcontext.Request) *fwcontext.Response) *fwcontext.Response {
		writer, _ := request.ResponseWriter()
		err := writer.(interface {
			BeforeCommit(func(http.Header) error) error
		}).BeforeCommit(func(header http.Header) error {
			hooks++
			header.Set("X-Commit", "accepted")
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return fwcontext.NewResponse().Code(http.StatusAccepted).Chunk([][]byte{[]byte("one"), []byte("two")})
	})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	var transport http.ResponseWriter = rec
	for range layers {
		transport = reviewTransparentWriter{transport}
	}
	newTestHTTPHandler(t, app).ServeHTTP(transport, req)
	result := rec.Result()
	defer result.Body.Close()
	if result.StatusCode != http.StatusAccepted || result.Header.Get("X-Commit") != "accepted" || rec.Body.String() != "onetwo" || hooks != 1 {
		t.Fatalf("首次物理刷新先于业务提交：状态 %d，头 %v，正文 %q，钩子 %d", result.StatusCode, result.Header, rec.Body.String(), hooks)
	}
}

// 业务首次刷新在本次调用触发持久化。即使没有待写字节，也要返回已发生的提交错误。
func TestCompressionFlushReturnsGETCommitFailure(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": true, "min_size": 1024})
	failure := &testCommitFailure{status: http.StatusConflict}
	var flushErr error
	mustHTTPMiddleware(t, app).Pipe(func(request *fwcontext.Request, _ func(*fwcontext.Request) *fwcontext.Response) *fwcontext.Response {
		writer, _ := request.ResponseWriter()
		if err := writer.(interface {
			BeforeCommit(func(http.Header) error) error
		}).BeforeCommit(func(http.Header) error { return failure }); err != nil {
			t.Fatal(err)
		}
		flushErr = http.NewResponseController(writer).Flush()
		return fwcontext.NewCommittedResponse(http.StatusConflict)
	})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	newTestHTTPHandler(t, app).ServeHTTP(rec, req)
	if !errors.Is(flushErr, failure) || rec.Code != http.StatusConflict || rec.Body.String() != http.StatusText(http.StatusConflict) {
		t.Fatalf("实际提交失败，Flush 应同步返回原因：err=%v 状态 %d，正文 %q", flushErr, rec.Code, rec.Body.String())
	}
}

// 中间件保留 Unwrap 的透明包装不会推迟真实提交，业务不能误报已完成响应。
func TestEmptySendReadsCommitFailureThroughTransparentWriter(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": false})
	failure := &testCommitFailure{status: http.StatusConflict}
	var sendErr error
	mustHTTPMiddleware(t, app).Pipe(func(request *fwcontext.Request, _ func(*fwcontext.Request) *fwcontext.Response) *fwcontext.Response {
		writer, _ := request.ResponseWriter()
		if err := writer.(interface {
			BeforeCommit(func(http.Header) error) error
		}).BeforeCommit(func(http.Header) error { return failure }); err != nil {
			t.Fatal(err)
		}
		sendErr = fwcontext.NewResponse().NoContent().Send(reviewTransparentWriter{writer})
		return fwcontext.NewCommittedResponse(http.StatusConflict)
	})
	rec := httptest.NewRecorder()
	newTestHTTPHandler(t, app).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if !errors.Is(sendErr, failure) || !fwcontext.IsResponseTransmissionError(sendErr) || rec.Code != http.StatusConflict {
		t.Fatalf("透明中间件遮挡了已经发生的提交错误：err=%v 状态 %d", sendErr, rec.Code)
	}
}

// 下层包装可能同时报告不支持可选能力与传输失败；真实 I/O 错误仍应结束分块传输。
func TestChunkDoesNotSwallowTransportErrorJoinedWithUnsupported(t *testing.T) {
	failure := errors.New("网络连接已关闭")
	rec := httptest.NewRecorder()
	writer := &networkFlushFailureWriter{ResponseWriter: rec, failure: errors.Join(http.ErrNotSupported, failure)}
	err := fwcontext.NewResponse().Chunk([][]byte{[]byte("first"), []byte("second")}).Send(writer)
	if !errors.Is(err, failure) || !fwcontext.IsResponseTransmissionError(err) || rec.Body.String() != "first" {
		t.Fatalf("刷新同时报告实际传输错误时继续发送了数据：err=%v body=%q", err, rec.Body.String())
	}
}

func TestCompressedChunkPreservesJoinedFlushErrors(t *testing.T) {
	failure := errors.New("网络刷新失败")
	recorder := httptest.NewRecorder()
	transport := &networkFlushFailureWriter{ResponseWriter: recorder, failure: errors.Join(http.ErrNotSupported, failure)}
	status := newStatusTrackingResponseWriter(transport)
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Header.Set("Accept-Encoding", "gzip")
	compressed := NewCompressionResponseWriter(status, request, 1, nil)
	compressed.bodyPolicy = status
	defer compressed.Abort()
	err := fwcontext.NewResponse().ContentType("text/plain").Chunk([][]byte{[]byte("first"), []byte("second")}).Send(compressed)
	if !errors.Is(err, failure) || !fwcontext.IsResponseTransmissionError(err) || transport.flushes != 1 || !errors.Is(compressed.compressionErr, failure) {
		t.Fatalf("直接压缩写入器不得吞掉联合错误中的传输失败：err=%v flushes=%d stored=%v", err, transport.flushes, compressed.compressionErr)
	}
}
