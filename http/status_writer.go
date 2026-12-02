package http

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"strconv"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/httpwriter"
)

var (
	// ErrResponseBoundaryCrossed 表示最终响应已经提交或连接所有权已经转移。
	ErrResponseBoundaryCrossed = errors.New("HTTP 响应边界已经越过")
	// ErrInvalidBeforeCommitHook 表示调用方尝试注册空的提交钩子。
	ErrInvalidBeforeCommitHook = errors.New("HTTP 提交钩子不能为空")
)

// beforeCommitHook 在最终响应头提交前执行；1xx 不触发该钩子。
type beforeCommitHook func(http.Header) error

type responseCommitState uint8

// 无显式实体长度时，由底层协议决定如何分帧。
const unknownResponseLength int64 = -1

const (
	responseStateOpen responseCommitState = iota
	responseStatePreparing
	responseStateFinalCommitted
	responseStateHijacked
)

// responseCommitStatusProvider 允许提交钩子把已知冲突映射成安全的最终状态。
type responseCommitStatusProvider interface {
	ResponseCommitStatus() int
}

// isNilHTTPResponseWriter 同时识别 nil 接口和携带 typed nil 的响应写入器。
func isNilHTTPResponseWriter(writer http.ResponseWriter) bool {
	if writer == nil {
		return true
	}
	value := reflect.ValueOf(writer)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

// statusTrackingResponseWriter 统一管理 Open、Informational、FinalCommitted 和 Hijacked 状态。
// ResponseWriter 与 net/http 一样只允许在单个 Handler 调用链内使用，不额外承诺并发写安全。
type statusTrackingResponseWriter struct {
	http.ResponseWriter
	status          int
	state           responseCommitState
	hooks           []beforeCommitHook
	hooksRun        bool
	commitErr       error
	transportErr    error
	remainingLength int64
	representation  *CompressionResponseWriter
	aborted         bool
	suppressBody    bool
	method          interface{ Method(...bool) string }
}

// newStatusTrackingResponseWriter 创建带最终提交事务和状态跟踪能力的响应写入器。
func newStatusTrackingResponseWriter(w http.ResponseWriter) *statusTrackingResponseWriter {
	return &statusTrackingResponseWriter{
		ResponseWriter:  w,
		status:          http.StatusOK,
		remainingLength: unknownResponseLength,
	}
}

// BeforeCommit 注册最终提交钩子。钩子按注册顺序执行，并且整个请求最多执行一次。
func (w *statusTrackingResponseWriter) BeforeCommit(hook func(http.Header) error) error {
	if w == nil || w.state != responseStateOpen || w.hooksRun {
		return ErrResponseBoundaryCrossed
	}
	if hook == nil {
		return ErrInvalidBeforeCommitHook
	}
	w.hooks = append(w.hooks, hook)
	return nil
}

// WriteHeader 立即透传任意数量的 1xx；首个 2xx-9xx 才锁定最终状态。
func (w *statusTrackingResponseWriter) WriteHeader(statusCode int) {
	if w == nil || w.state != responseStateOpen {
		return
	}
	if isInterimHTTPStatus(statusCode) {
		w.ResponseWriter.WriteHeader(statusCode)
		return
	}
	w.commitFinal(statusCode)
}

// isInterimHTTPStatus 与 net/http 保持一致：除 101 外的 1xx 可以在最终响应前重复发送。
func isInterimHTTPStatus(statusCode int) bool {
	return statusCode >= http.StatusContinue && statusCode < http.StatusOK && statusCode != http.StatusSwitchingProtocols
}

// Write 在隐式最终提交 200 后写出实体；提交钩子失败时拒绝泄漏业务实体。
func (w *statusTrackingResponseWriter) Write(body []byte) (int, error) {
	if w == nil || w.state == responseStatePreparing {
		return 0, ErrResponseBoundaryCrossed
	}
	if w.state == responseStateHijacked {
		return 0, http.ErrHijacked
	}
	if w.state == responseStateOpen {
		w.commitFinal(http.StatusOK)
	}
	if w.aborted {
		return 0, httpwriter.CommitOutcome(w.commitErr, w.transportErr)
	}
	if w.suppressBody {
		return len(body), nil
	}
	if !responseAllowsBody(w.status) {
		if len(body) == 0 {
			return 0, nil
		}
		// 在掌握最终状态的边界标记拒写，业务包装器添加上下文后仍可区分独立网络错误。
		return 0, httpwriter.RefuseWrite(http.ErrBodyNotAllowed)
	}
	if w.remainingLength == unknownResponseLength {
		return w.ResponseWriter.Write(body)
	}
	// 在 HTTP/1 和 HTTP/2 的缓冲分歧之前拒绝越界写入，已接受的实体仍可正常结束。
	if int64(len(body)) > w.remainingLength {
		return 0, httpwriter.RefuseWrite(http.ErrContentLength)
	}
	n, err := w.ResponseWriter.Write(body)
	w.remainingLength -= int64(n)
	return n, err
}

func (w *statusTrackingResponseWriter) commitFinal(statusCode int) {
	if w == nil || w.state != responseStateOpen {
		return
	}
	if err := w.prepareFinal(); err != nil {
		w.commitFailure(err)
		return
	}
	w.status = statusCode
	w.state = responseStateFinalCommitted
	// 长度必须是提交钩子和编码协商之后的值。HEAD 及无实体状态只携带表示元数据。
	if !w.suppressBody && responseAllowsBody(statusCode) && w.Header().Get("Transfer-Encoding") == "" {
		if length := w.Header().Get("Content-Length"); length != "" {
			if n, err := strconv.ParseUint(length, 10, 63); err == nil {
				w.remainingLength = int64(n)
			}
		}
	}
	w.ResponseWriter.WriteHeader(statusCode)
}

func responseAllowsBody(status int) bool {
	return status >= http.StatusOK && status != http.StatusNoContent && status != http.StatusNotModified
}

// 已提交的有效实体可在局部拒写或替代页送达后正常结束，漏发的定长字节和独立 I/O 错误仍须中止。
func (w *statusTrackingResponseWriter) handledTransmissionError(err error) bool {
	return w != nil && w.state == responseStateFinalCommitted && w.remainingLength <= 0 && httpwriter.IsHandledCommit(err, false)
}

// prepareFinal 在最终提交时冻结有效方法，让压缩协商使用所有提交钩子写完的响应头。
func (w *statusTrackingResponseWriter) prepareFinal() error {
	w.suppressBody = w.BodySuppressed()
	w.method = nil
	return w.runBeforeCommitHooks()
}

func (w *statusTrackingResponseWriter) runBeforeCommitHooks() error {
	if w.hooksRun {
		return w.commitErr
	}
	w.hooksRun = true
	w.state = responseStatePreparing
	var result error
	for _, hook := range w.hooks {
		result = errors.Join(result, invokeBeforeCommitHook(hook, w.Header()))
	}
	w.hooks = nil
	w.state = responseStateOpen
	w.commitErr = httpwriter.CommitOutcome(result, nil)
	return w.commitErr
}

func invokeBeforeCommitHook(hook beforeCommitHook, header http.Header) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("HTTP 提交钩子 panic: %v", recovered)
		}
	}()
	return hook(header)
}

func (w *statusTrackingResponseWriter) commitFailure(err error) {
	status := http.StatusInternalServerError
	var provider responseCommitStatusProvider
	if errors.As(err, &provider) {
		candidate := provider.ResponseCommitStatus()
		if candidate >= http.StatusBadRequest && candidate <= 599 {
			status = candidate
		}
	}
	header := w.Header()
	for key := range header {
		delete(header, key)
	}
	header.Set("Content-Type", "text/plain; charset=utf-8")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cache-Control", "no-store")
	w.status = status
	w.state = responseStateFinalCommitted
	w.commitErr = err
	w.transportErr = nil
	w.aborted = true
	w.ResponseWriter.WriteHeader(status)
	if !w.suppressBody {
		_, w.transportErr = checkedBodyWriter{w.ResponseWriter}.Write([]byte(http.StatusText(status)))
	}
}

// CommitEmpty 确保没有显式输出的 Handler 仍经过提交钩子并形成 200 空响应。
func (w *statusTrackingResponseWriter) CommitEmpty() {
	if w != nil && w.state == responseStateOpen {
		w.commitFinal(http.StatusOK)
	}
}

// ResetUncommitted 清除尚未最终提交的业务头与待运行的提交前钩子，且不会重放已运行的钩子。
func (w *statusTrackingResponseWriter) ResetUncommitted() bool {
	if w == nil || w.state != responseStateOpen || w.commitErr != nil {
		return false
	}
	clear(w.Header())
	w.hooks = nil
	w.status = http.StatusOK
	w.commitErr = nil
	w.transportErr = nil
	w.aborted = false
	return true
}

// SuppressBody 保证 HEAD 的正常响应和内核级错误都不会输出实体。
func (w *statusTrackingResponseWriter) SuppressBody(suppress bool) {
	if w != nil && w.state == responseStateOpen {
		w.suppressBody = suppress
	}
}

// BodySuppressed 供响应和压缩层读取同一实体策略；提交后只返回冻结值。
func (w *statusTrackingResponseWriter) BodySuppressed() bool {
	return w != nil && (w.suppressBody || w.method != nil && w.method.Method() == http.MethodHead)
}

// Status 返回已确认的最终状态；尚未最终提交时返回隐式默认值 200。
func (w *statusTrackingResponseWriter) Status() int {
	if w == nil {
		return http.StatusInternalServerError
	}
	return w.status
}

// Written 判断最终响应是否已经提交或连接是否已经被成功劫持。
func (w *statusTrackingResponseWriter) Written() bool {
	return w != nil && (w.state == responseStateFinalCommitted || w.state == responseStateHijacked)
}

// Hijacked 判断底层连接所有权是否已经转移。
func (w *statusTrackingResponseWriter) Hijacked() bool {
	return w != nil && w.state == responseStateHijacked
}

// CommitError 返回提交钩子的累计错误。
func (w *statusTrackingResponseWriter) CommitError() error {
	if w == nil {
		return ErrResponseBoundaryCrossed
	}
	return w.commitErr
}

// Unwrap 允许 http.ResponseController 继续查找底层能力。
func (w *statusTrackingResponseWriter) Unwrap() http.ResponseWriter {
	if w == nil {
		return nil
	}
	return w.ResponseWriter
}

// Flush 是旧具体类型的兼容入口；真实请求链通过自适应 facade 仅在底层支持时暴露 Flusher。
// Deprecated: 新代码应对 ServeHTTP 提供的 writer 使用 http.NewResponseController(writer).Flush()。
func (w *statusTrackingResponseWriter) Flush() {
	_ = w.flushResponse()
}

// FlushError 让标准控制器在旧具体写入器上也能观察刷新错误。
func (w *statusTrackingResponseWriter) FlushError() error { return w.flushResponse() }

func (w *statusTrackingResponseWriter) flushResponse() error {
	if w == nil || w.state == responseStatePreparing {
		return ErrResponseBoundaryCrossed
	}
	if w.state == responseStateHijacked {
		return http.ErrHijacked
	}
	if w.state == responseStateOpen {
		w.commitFinal(http.StatusOK)
	}
	flushErr := httpwriter.Flush(w.ResponseWriter)
	if w.aborted && flushErr != nil && !httpwriter.IsOnlyUnsupported(flushErr) {
		w.transportErr = errors.Join(w.transportErr, flushErr)
	}
	return errors.Join(httpwriter.CommitOutcome(w.commitErr, w.transportErr), flushErr)
}

// Hijack 是旧具体类型的兼容入口；不支持时稳定返回 http.ErrNotSupported。
func (w *statusTrackingResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.hijackResponse()
}

func (w *statusTrackingResponseWriter) hijackResponse() (net.Conn, *bufio.ReadWriter, error) {
	if w == nil {
		return nil, nil, ErrResponseBoundaryCrossed
	}
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	if w.state != responseStateOpen {
		return nil, nil, ErrResponseBoundaryCrossed
	}
	if err := w.runBeforeCommitHooks(); err != nil {
		w.commitFailure(err)
		return nil, nil, err
	}
	connection, readWriter, err := hijacker.Hijack()
	if err != nil {
		return nil, nil, err
	}
	w.state = responseStateHijacked
	w.status = 0
	return connection, readWriter, nil
}

// Push 是旧具体类型的兼容入口；不支持时稳定返回 http.ErrNotSupported。
func (w *statusTrackingResponseWriter) Push(target string, opts *http.PushOptions) error {
	return w.pushResponse(target, opts)
}

func (w *statusTrackingResponseWriter) pushResponse(target string, opts *http.PushOptions) error {
	if w == nil || w.state == responseStateHijacked {
		return ErrResponseBoundaryCrossed
	}
	pusher, ok := w.ResponseWriter.(http.Pusher)
	if !ok {
		return http.ErrNotSupported
	}
	return pusher.Push(target, opts)
}

// headResponseWriter 保留状态码和响应头，但丢弃 HEAD 动态响应的实体字节。
type headResponseWriter struct {
	http.ResponseWriter
}

// Status 返回底层已记录状态，供标准库路由处理器生成终结器响应快照。
func (w *headResponseWriter) Status() int {
	if provider, ok := w.ResponseWriter.(interface{ Status() int }); ok {
		return provider.Status()
	}
	return http.StatusOK
}

func (w *headResponseWriter) Write(body []byte) (int, error) {
	w.ResponseWriter.WriteHeader(http.StatusOK)
	// 空写穿过压缩层以触发最终提交，同时保持 HEAD 不输出任何实体字节。
	if _, err := w.ResponseWriter.Write(nil); err != nil {
		return 0, err
	}
	return len(body), nil
}

// Unwrap 允许 ResponseController 穿透 HEAD 实体抑制层。
func (w *headResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *headResponseWriter) Flush() {
	_ = w.flushResponse()
}

// FlushError 保留 HEAD 包装层之下的同步刷新错误。
func (w *headResponseWriter) FlushError() error { return w.flushResponse() }

func (w *headResponseWriter) flushResponse() error {
	return httpwriter.Flush(w.ResponseWriter)
}

func (w *headResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.hijackResponse()
}

func (w *headResponseWriter) hijackResponse() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *headResponseWriter) Push(target string, options *http.PushOptions) error {
	return w.pushResponse(target, options)
}

func (w *headResponseWriter) pushResponse(target string, options *http.PushOptions) error {
	return pushThroughResponseWriter(w.ResponseWriter, target, options)
}
