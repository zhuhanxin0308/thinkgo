package http

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/httpheader"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/httpwriter"
)

const maxIdleCompressionWritersPerPool = 64

// ErrContentEncodingNotAcceptable 表示无法在保留响应语义的前提下提供客户端接受的表示。
var ErrContentEncodingNotAcceptable = errors.New("no acceptable response content encoding")

const (
	maxAcceptEncodingBytes   = 8192
	maxAcceptEncodingEntries = 64
)

// compressionPoolKey 标识同编码、同压缩级别的一组可复用压缩器。
type compressionPoolKey struct {
	encoding string
	level    int
}

var compressionWriterPools = struct {
	lock  sync.Mutex
	pools map[compressionPoolKey]*compressionWriterPool
}{
	pools: make(map[compressionPoolKey]*compressionWriterPool),
}

// compressionWriterPool 维护某一类压缩器的空闲实例栈，保证同编码请求优先复用最近归还的对象。
type compressionWriterPool struct {
	lock    sync.Mutex
	writers []*pooledCompressionWriter
}

// Get 取出一个空闲压缩器。
func (p *compressionWriterPool) Get() *pooledCompressionWriter {
	p.lock.Lock()
	defer p.lock.Unlock()

	if len(p.writers) == 0 {
		return nil
	}

	lastIndex := len(p.writers) - 1
	writer := p.writers[lastIndex]
	p.writers[lastIndex] = nil
	p.writers = p.writers[:lastIndex]
	return writer
}

// Put 归还一个空闲压缩器。
func (p *compressionWriterPool) Put(writer *pooledCompressionWriter) {
	if writer == nil {
		return
	}

	p.lock.Lock()
	if len(p.writers) < maxIdleCompressionWritersPerPool {
		p.writers = append(p.writers, writer)
	}
	p.lock.Unlock()
}

// pooledCompressionWriter 封装可复用压缩器，并在关闭后归还到对应对象池。
type pooledCompressionWriter struct {
	writer  io.WriteCloser
	reset   func(io.Writer)
	flush   func() error
	release func(*pooledCompressionWriter)
	inUse   bool
}

// Write 透传压缩写入。
func (w *pooledCompressionWriter) Write(b []byte) (int, error) {
	return w.writer.Write(b)
}

// Flush 把压缩器内部缓冲刷新到下游写入器。
func (w *pooledCompressionWriter) Flush() error {
	if w.flush == nil {
		return nil
	}
	return w.flush()
}

// Close 关闭压缩流并把实例归还给对象池，避免重复分配压缩器状态机。
func (w *pooledCompressionWriter) Close() error {
	if w == nil || !w.inUse {
		return nil
	}

	err := w.writer.Close()
	w.inUse = false
	if w.reset != nil {
		w.reset(io.Discard)
	}
	if err == nil && w.release != nil {
		w.release(w)
	}
	return err
}

// bind 将池化压缩器重新绑定到当前请求的响应写入器。
func (w *pooledCompressionWriter) bind(target io.Writer) {
	w.reset(target)
	w.inUse = true
}

// CompressionResponseWriter 为响应提供按需压缩能力，并在达到阈值前先做缓冲。
type CompressionResponseWriter struct {
	io.Writer
	http.ResponseWriter
	encoding       string
	encoded        bool
	minSize        int
	levels         map[string]int
	headerSet      bool
	wroteHeader    bool
	closed         bool
	statusCode     int
	buffer         bytes.Buffer
	pooledWriter   *pooledCompressionWriter
	compressionErr error
	bodyPolicy     *statusTrackingResponseWriter
	inner          *CompressionResponseWriter
	rawHead        bool
	identityDenied bool
	encodingPrefs  acceptEncodingPreferences
	rejected       bool
}

// NewCompressionResponseWriter 创建按需压缩写入器。嵌套时由最接近传输的压缩器协商编码。
// 需要协调框架提交钩子和物理提交状态的包装器，应通过 Unwrap 或 FrameworkResponseWriter 公开下层。
// 独立 net/http 服务须保留底层写截止时间能力以中止网络传输。调用方应检查 Write、FlushError 和 Close 的错误。
func NewCompressionResponseWriter(w http.ResponseWriter, r *http.Request, minSize int, levels map[string]int) *CompressionResponseWriter {
	return newCompressionResponseWriter(w, r, minSize, levels, true)
}

// newConfiguredCompressionResponseWriter 使用启动阶段已经冻结的配置，避免每个请求重复复制压缩级别。
func newConfiguredCompressionResponseWriter(w http.ResponseWriter, r *http.Request, minSize int, levels map[string]int) *CompressionResponseWriter {
	return newCompressionResponseWriter(w, r, minSize, levels, false)
}

func newCompressionResponseWriter(w http.ResponseWriter, r *http.Request, minSize int, levels map[string]int, cloneLevels bool) *CompressionResponseWriter {
	var preferences acceptEncodingPreferences
	if r != nil {
		preferences = parseAcceptEncodingFields(r.Header.Values("Accept-Encoding"))
	}

	if minSize < 0 {
		minSize = 0
	}
	if minSize > 8<<20 {
		minSize = 8 << 20
	}
	copiedLevels := levels
	if cloneLevels {
		copiedLevels = make(map[string]int, len(levels))
	}
	if cloneLevels {
		duplicatedLevels := make(map[string]bool)
		for algorithm, level := range levels {
			normalized := strings.ToLower(strings.TrimSpace(algorithm))
			if duplicatedLevels[normalized] {
				continue
			}
			if _, exists := copiedLevels[normalized]; exists {
				// 公共构造器无法返回配置错误，发生大小写冲突时回退算法默认等级以保持确定性。
				delete(copiedLevels, normalized)
				duplicatedLevels[normalized] = true
				continue
			}
			copiedLevels[normalized] = level
		}
	}
	writer := &CompressionResponseWriter{
		ResponseWriter: w,
		encoding:       preferences.preferredCompression(),
		identityDenied: preferences.quality("identity") == 0,
		encodingPrefs:  preferences,
		minSize:        minSize,
		levels:         copiedLevels,
		statusCode:     http.StatusOK,
		rawHead:        r != nil && r.Method == http.MethodHead,
	}
	writer.inner, writer.bodyPolicy = compressionBoundary(w)
	addVaryHeader(writer.Header(), "Accept-Encoding")
	return writer
}

// WriteHeader 先缓存状态码，等待拿到响应体大小后再决定是否压缩。
func (w *CompressionResponseWriter) WriteHeader(code int) {
	if w.commitInProgress() {
		return
	}
	if isInterimHTTPStatus(code) {
		if w.closed || w.headerSet || w.wroteHeader {
			return
		}
		w.ResponseWriter.WriteHeader(code)
		return
	}
	if w.closed || w.headerSet || w.wroteHeader {
		return
	}
	w.headerSet = true
	w.statusCode = code
}

// Write 在满足阈值前先缓冲，小响应直接透传，避免压缩收益为负。
func (w *CompressionResponseWriter) Write(b []byte) (int, error) {
	if err := w.checkWritable(); err != nil {
		return 0, err
	}
	// 首次 Write 即确定逻辑状态码，包括空写入；物理提交仍可延迟到阈值或 Flush。
	if !w.headerSet {
		w.WriteHeader(http.StatusOK)
	}
	w.ensureContentType(b)
	if w.inner == nil && w.bodyPolicy != nil && w.BodySuppressed() {
		// HEAD 无需等待压缩阈值；提交钩子失败必须在本次 Write 返回。
		w.buffer.Reset()
		w.startWriter(false)
		if err := w.bodyPolicy.CommitError(); err != nil {
			return 0, err
		}
		return len(b), nil
	}
	if w.wroteHeader {
		return w.writeBody(b)
	}

	// 阈值前统一暂存，即使内容类型无需压缩，也为尚未 Flush 的流式响应保留异常回滚能力。
	if w.minSize > 0 && w.buffer.Len()+len(b) < w.minSize {
		return w.buffer.Write(b)
	}

	w.startWriter(false)
	if err := w.flushBufferedBody(); err != nil {
		w.recordBodyError(err)
		return 0, err
	}
	return w.writeBody(b)
}

func (w *CompressionResponseWriter) ensureContentType(current []byte) {
	if len(current) == 0 || w.Header().Get("Content-Type") != "" {
		return
	}
	sampleSize := w.buffer.Len() + len(current)
	if sampleSize > 512 {
		sampleSize = 512
	}
	sample := make([]byte, 0, sampleSize)
	if w.buffer.Len() > 0 {
		buffered := w.buffer.Bytes()
		if len(buffered) > sampleSize {
			buffered = buffered[:sampleSize]
		}
		sample = append(sample, buffered...)
	}
	remaining := sampleSize - len(sample)
	if remaining > 0 {
		sample = append(sample, current[:remaining]...)
	}
	w.Header().Set("Content-Type", http.DetectContentType(sample))
}

// Close 在请求结束时补写尚未刷出的缓冲区，并关闭压缩器。
func (w *CompressionResponseWriter) Close() error {
	if w.commitInProgress() {
		return ErrResponseBoundaryCrossed
	}
	if err := w.checkLateDigest(); err != nil {
		return err
	}
	if w.rejected {
		// 业务可在首个 Write/Flush 后补写尾部，拒绝终态必须再次清除原表示验证信息。
		httpheader.RemoveRepresentationValidators(w.Header())
	}
	if w.closed {
		return w.compressionErr
	}
	w.closed = true
	if err := w.forwardingError(); err != nil {
		if w.buffer.Len() > 0 {
			w.buffer.Reset()
			w.compressionErr = errors.Join(w.compressionErr, err)
		}
		return w.compressionErr
	}
	if !w.wroteHeader {
		w.startWriter(true)
		err := w.flushBufferedBody()
		if httpwriter.IsOnlyWriteRefusal(err) {
			// 阈值前已返回写入成功，首次实际写入的拒绝必须从 Close 交付。
			w.compressionErr = errors.Join(w.compressionErr, err)
		} else {
			w.recordBodyError(err)
		}
	}
	if w.pooledWriter != nil {
		w.recordBodyError(w.pooledWriter.Close())
		w.pooledWriter = nil
	}
	return w.compressionErr
}

// Abort 丢弃失败响应的剩余内容并释放压缩器，绝不向客户端补写成功尾部。
func (w *CompressionResponseWriter) Abort() {
	if w == nil || w.commitInProgress() {
		return
	}
	if w.rejected {
		httpheader.RemoveRepresentationValidators(w.Header())
	}
	if w.closed {
		return
	}
	w.closed = true
	w.buffer.Reset()
	if w.pooledWriter != nil {
		// Reset 先切断网络输出，再关闭并归还对象池，避免截断 gzip 被补成有效压缩流。
		w.pooledWriter.reset(io.Discard)
		_ = w.pooledWriter.Close()
		w.pooledWriter = nil
	}
}

// ResetUncommitted 丢弃尚未提交的业务缓冲和响应头，并同步重置底层未提交写入器的钩子与头状态，供统一异常处理安全重写响应。
func (w *CompressionResponseWriter) ResetUncommitted() bool {
	if w == nil || w.closed || w.commitInProgress() || w.wroteHeader && w.inner == nil {
		return false
	}
	if !resetUnderlyingUncommitted(w.ResponseWriter) {
		return false
	}
	w.buffer.Reset()
	w.headerSet = false
	w.wroteHeader = false
	w.statusCode = http.StatusOK
	w.Writer = nil
	w.compressionErr = nil
	w.rejected = false
	clear(w.Header())
	addVaryHeader(w.Header(), "Accept-Encoding")
	return true
}

func resetUnderlyingUncommitted(writer http.ResponseWriter) bool {
	for range maxWriterObservationLayers {
		switch current := writer.(type) {
		case interface{ ResetUncommitted() bool }:
			return current.ResetUncommitted()
		case interface{ FrameworkResponseWriter() http.ResponseWriter }:
			writer = current.FrameworkResponseWriter()
		case interface{ Unwrap() http.ResponseWriter }:
			writer = current.Unwrap()
		default:
			return true
		}
	}
	return false
}

func (w *CompressionResponseWriter) hasStarted() bool {
	return w != nil && (w.closed || w.headerSet || w.wroteHeader || w.buffer.Len() > 0)
}

// Flush 是旧具体类型的兼容入口；真实请求链只在底层支持时通过自适应 facade 暴露 Flusher。
// Deprecated: 新代码应对 ServeHTTP 提供的 writer 使用 http.NewResponseController(writer).Flush()。
func (w *CompressionResponseWriter) Flush() {
	_ = w.flushResponse()
}

// FlushError 同时返回压缩及底层刷新错误，供标准控制器和直接调用者使用。
func (w *CompressionResponseWriter) FlushError() error { return w.flushResponse() }

// flushResponse 保留压缩错误，供自适应 facade 的 FlushError 返回给 ResponseController。
func (w *CompressionResponseWriter) flushResponse() error {
	if err := w.checkWritable(); err != nil {
		return err
	}
	var bodyErr error
	if !w.wroteHeader {
		w.startWriter(true)
		bodyErr = w.flushBufferedBody()
		w.recordBodyError(bodyErr)
	}
	if w.pooledWriter != nil {
		err := w.pooledWriter.Flush()
		w.recordBodyError(err)
		bodyErr = errors.Join(bodyErr, err)
	}
	// 包装器可以自定义刷新。已送达的替代响应同步报告，真实传输失败继续保留到关闭。
	flushErr := httpwriter.Flush(w.ResponseWriter)
	if httpwriter.IsOnlyUnsupported(flushErr) {
		flushErr = nil
	}
	if flushErr != nil && !httpwriter.IsHandledCommit(flushErr, true) {
		w.recordTransportError(flushErr)
	}
	var commitErr error
	if w.bodyPolicy != nil {
		commitErr = w.bodyPolicy.CommitError()
	} else if bodyErr == nil && flushErr == nil {
		commitErr = commitErrorThrough(w.ResponseWriter)
	}
	return errors.Join(bodyErr, flushErr, commitErr, w.compressionErr)
}

// startWriter 在首次物理提交时选择编码；钩子可能刚为原表示添加摘要或声明尾字段。
func (w *CompressionResponseWriter) startWriter(allowSmallPlain bool) {
	if w.wroteHeader {
		return
	}
	if w.inner != nil {
		// 嵌套包装只传递原字节，由掌握物理提交的内层统一协商并运行提交钩子。
		w.commitHeader(w.ResponseWriter)
		return
	}
	tracker := w.bodyPolicy
	if tracker != nil && tracker.Written() {
		// 新安装的公开包装器只能延续已发送响应的编码和状态。
		w.statusCode = tracker.Status()
		w.Writer = w.ResponseWriter
		w.wroteHeader = true
		if tracker.transportErr != nil {
			w.compressionErr = errors.Join(w.compressionErr, tracker.transportErr)
		}
		return
	}
	if tracker != nil && tracker.prepareFinal() != nil {
		// 底层按钩子错误提交失败响应，后续写入也由它返回同一错误。
		w.buffer.Reset()
		w.commitHeader(w.ResponseWriter)
		if tracker.transportErr != nil {
			w.compressionErr = errors.Join(w.compressionErr, tracker.transportErr)
		}
		return
	}
	addVaryHeader(w.Header(), "Accept-Encoding")
	if w.rawHead || tracker != nil && tracker.BodySuppressed() {
		w.commitHeader(w.ResponseWriter)
		return
	}
	if w.shouldBypassRepresentation(w.statusCode, w.Header().Get("Content-Type")) ||
		(allowSmallPlain && w.allowSmallPlainResponse()) {
		w.startPlainWriter()
		return
	}
	w.startCompressedWriter()
}

// BodySuppressed 与最终状态写入器使用相同的 HEAD 判定。
func (w *CompressionResponseWriter) BodySuppressed() bool {
	return w.rawHead || w.bodyPolicy != nil && w.bodyPolicy.BodySuppressed()
}

// CanReportHeadLength 判断等价 GET 是否会原样发送已知长度的表示。
func (w *CompressionResponseWriter) CanReportHeadLength(status int, size int64, sample []byte) bool {
	if w.inner != nil {
		return w.inner.CanReportHeadLength(status, size, sample)
	}
	if w.responseCodingRejected() {
		return false
	}
	if w.identityDenied {
		return true
	}
	if size == 0 || size < int64(w.minSize) {
		return true
	}
	contentType := w.Header().Get("Content-Type")
	if contentType == "" && len(sample) > 0 {
		contentType = http.DetectContentType(sample)
	}
	return w.shouldBypassRepresentation(status, contentType)
}

func (w *CompressionResponseWriter) shouldBypassRepresentation(status int, contentType string) bool {
	if w.encoding == "" {
		return true
	}
	for line := range responseFieldValues(w.Header(), "Content-Encoding") {
		if strings.TrimSpace(line) != "" {
			return true
		}
	}
	if status < http.StatusOK || status == http.StatusNoContent || status == http.StatusResetContent || status == http.StatusNotModified || status == http.StatusPartialContent {
		return true
	}
	if w.Header().Get("Content-Range") != "" {
		return true
	}
	for _, value := range w.Header().Values("Cache-Control") {
		if headerTokenContains(value, "no-transform") {
			return true
		}
	}
	// 强标签与摘要都依赖原表示字节，只有保留原实体才能继续使用业务提供的验证信息。
	if httpheader.RequiresOriginalRepresentation(w.Header()) {
		return true
	}

	contentType = strings.ToLower(contentType)
	return (strings.HasPrefix(contentType, "image/") && !strings.HasPrefix(contentType, "image/svg+xml")) ||
		strings.HasPrefix(contentType, "video/") ||
		strings.HasPrefix(contentType, "audio/") ||
		strings.HasPrefix(contentType, "application/octet-stream") ||
		strings.HasPrefix(contentType, "application/zip") ||
		strings.HasPrefix(contentType, "application/gzip") ||
		strings.HasPrefix(contentType, "text/event-stream")
}

// startPlainWriter 切换到普通写出模式。
func (w *CompressionResponseWriter) startPlainWriter() {
	if w.statusCode >= http.StatusOK && w.statusCode != http.StatusNoContent && w.statusCode != http.StatusResetContent && w.statusCode != http.StatusNotModified &&
		w.responseCodingRejected() {
		// 无法转换的原表示也不能违反协商：发送无实体 406，丢弃原正文及其验证信息。
		for name := range w.Header() {
			switch http.CanonicalHeaderKey(name) {
			case "Content-Type", "Content-Length", "Content-Encoding", "Content-Range", "Last-Modified", "Trailer":
				delete(w.Header(), name)
			}
		}
		httpheader.RemoveRepresentationValidators(w.Header())
		w.Header().Set("Content-Length", "0")
		w.statusCode = http.StatusNotAcceptable
		w.rejected = true
		if w.bodyPolicy != nil {
			w.bodyPolicy.representation = w
		}
		w.buffer.Reset()
		w.commitHeader(io.Discard)
		return
	}

	if w.bodyPolicy == nil {
		w.commitHeader(framedBodyWriter(w.ResponseWriter, w.statusCode))
		return
	}
	w.commitHeader(w.ResponseWriter)
}

func (w *CompressionResponseWriter) commitHeader(body io.Writer) {
	w.ResponseWriter.WriteHeader(w.statusCode)
	w.Writer = body
	w.wroteHeader = true
}

// responseCodingRejected 检查原表示的每层内容编码，未编码响应沿用 identity 规则。
func (w *CompressionResponseWriter) responseCodingRejected() bool {
	if w.encodingPrefs.qualities == nil {
		return false
	}
	encoded := false
	for line := range responseFieldValues(w.Header(), "Content-Encoding") {
		for item := range strings.SplitSeq(line, ",") {
			coding := strings.ToLower(strings.TrimSpace(item))
			if coding == "" || coding == "identity" {
				continue
			}
			encoded = true
			if w.encodingPrefs.quality(coding) <= 0 {
				return true
			}
		}
	}
	return !encoded && w.identityDenied
}

// NegotiationError 返回已完成的 406 拒绝原因；它不属于 Write/Flush/Close 的传输错误。
func (w *CompressionResponseWriter) NegotiationError() error {
	if w != nil && w.inner != nil {
		return w.inner.NegotiationError()
	}
	if w != nil && w.rejected {
		return ErrContentEncodingNotAcceptable
	}
	return nil
}

// allowSmallPlainResponse 仅在客户端接受 identity 时应用尺寸优化，包含空 Flush 后续写入。
func (w *CompressionResponseWriter) allowSmallPlainResponse() bool {
	return !w.identityDenied && (w.buffer.Len() == 0 || (w.minSize > 0 && w.buffer.Len() < w.minSize))
}

// startCompressedWriter 初始化压缩器并写入压缩响应头。
func (w *CompressionResponseWriter) startCompressedWriter() {
	var (
		compressor *pooledCompressionWriter
		err        error
		level      int
	)

	switch w.encoding {
	case "zstd":
		level = 2
		zstdLevel := zstd.SpeedDefault
		if l, ok := w.levels["zstd"]; ok && l >= 1 && l <= 4 {
			level = l
			switch l {
			case 1:
				zstdLevel = zstd.SpeedFastest
			case 2:
				zstdLevel = zstd.SpeedDefault
			case 3:
				zstdLevel = zstd.SpeedBetterCompression
			case 4:
				zstdLevel = zstd.SpeedBestCompression
			}
		}
		compressor, err = getPooledCompressionWriter(w.encoding, level, w.ResponseWriter, zstd.WithEncoderLevel(zstdLevel))
	case "br":
		level = brotli.DefaultCompression
		if l, ok := w.levels["br"]; ok && l >= 0 && l <= 11 {
			level = l
		}
		compressor, err = getPooledCompressionWriter(w.encoding, level, w.ResponseWriter)
	case "gzip":
		level = gzip.DefaultCompression
		if l, ok := w.levels["gzip"]; ok && l >= gzip.HuffmanOnly && l <= gzip.BestCompression {
			level = l
		}
		compressor, err = getPooledCompressionWriter(w.encoding, level, w.ResponseWriter)
	case "deflate":
		level = zlib.DefaultCompression
		if l, ok := w.levels["deflate"]; ok && l >= zlib.HuffmanOnly && l <= zlib.BestCompression {
			level = l
		}
		compressor, err = getPooledCompressionWriter(w.encoding, level, w.ResponseWriter)
	default:
		w.startPlainWriter()
		return
	}

	if err != nil {
		w.compressionErr = errors.Join(w.compressionErr, err)
		w.startPlainWriter()
		return
	}

	// 业务可以直接向 Header 映射写入非规范拼写；任何原实体长度都不能随编码后的字节发送。
	for field := range w.Header() {
		if strings.EqualFold(field, "Content-Length") {
			delete(w.Header(), field)
		}
	}
	w.Header().Set("Content-Encoding", w.encoding)
	w.commitHeader(compressor)
	w.pooledWriter = compressor
	w.encoded = true
	if w.bodyPolicy != nil && !w.bodyPolicy.aborted {
		w.bodyPolicy.representation = w
	}
}

// flushBufferedBody 把阈值判断阶段暂存的响应体刷到最终写入器。
func (w *CompressionResponseWriter) flushBufferedBody() error {
	if w.buffer.Len() == 0 {
		return nil
	}
	_, err := checkedBodyWriter{w.Writer}.Write(w.buffer.Bytes())
	w.buffer.Reset()
	return err
}

// getPooledCompressionWriter 根据编码与级别借出已初始化的压缩器。
func getPooledCompressionWriter(encoding string, level int, target io.Writer, options ...zstd.EOption) (*pooledCompressionWriter, error) {
	target = checkedBodyWriter{target}
	key := compressionPoolKey{
		encoding: encoding,
		level:    level,
	}
	pool := getCompressionWriterPool(key)

	if borrowed := pool.Get(); borrowed != nil {
		borrowed.bind(target)
		return borrowed, nil
	}

	compressor, err := newPooledCompressionWriter(pool, key, options...)
	if err != nil {
		return nil, err
	}
	compressor.bind(target)
	return compressor, nil
}

// getCompressionWriterPool 返回指定编码桶对应的对象池。
func getCompressionWriterPool(key compressionPoolKey) *compressionWriterPool {
	compressionWriterPools.lock.Lock()
	defer compressionWriterPools.lock.Unlock()

	if pool, ok := compressionWriterPools.pools[key]; ok {
		return pool
	}

	pool := &compressionWriterPool{}
	compressionWriterPools.pools[key] = pool
	return pool
}

// newPooledCompressionWriter 创建一个可放回对象池的压缩器包装。
func newPooledCompressionWriter(pool *compressionWriterPool, key compressionPoolKey, options ...zstd.EOption) (*pooledCompressionWriter, error) {
	compressor := &pooledCompressionWriter{
		release: func(writer *pooledCompressionWriter) {
			pool.Put(writer)
		},
	}

	switch key.encoding {
	case "gzip":
		writer, err := gzip.NewWriterLevel(io.Discard, key.level)
		if err != nil {
			return nil, err
		}
		compressor.writer = writer
		compressor.reset = writer.Reset
		compressor.flush = writer.Flush
	case "deflate":
		// RFC 9110 的 deflate 编码要求 zlib 封装，而不是裸 DEFLATE 数据流。
		writer, err := zlib.NewWriterLevel(io.Discard, key.level)
		if err != nil {
			return nil, err
		}
		compressor.writer = writer
		compressor.reset = writer.Reset
		compressor.flush = writer.Flush
	case "br":
		writer := brotli.NewWriterLevel(io.Discard, key.level)
		compressor.writer = writer
		compressor.reset = writer.Reset
		compressor.flush = writer.Flush
	case "zstd":
		writer, err := zstd.NewWriter(io.Discard, options...)
		if err != nil {
			return nil, err
		}
		compressor.writer = writer
		compressor.reset = writer.Reset
		compressor.flush = writer.Flush
	default:
		return nil, errors.New("不支持的压缩算法")
	}

	return compressor, nil
}

// Unwrap 允许 http.ResponseController 访问底层写入器能力。
func (w *CompressionResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// Status 返回当前已记录或已提交状态，缓冲阶段立即反映显式 WriteHeader 状态码。
func (w *CompressionResponseWriter) Status() int {
	if w == nil {
		return http.StatusOK
	}
	if w.rejected {
		if w.wroteHeader {
			if provider, ok := w.ResponseWriter.(interface{ Status() int }); ok {
				return provider.Status()
			}
		}
		return http.StatusNotAcceptable
	}
	if w.headerSet && !w.wroteHeader {
		return w.statusCode
	}
	if w.inner != nil {
		return w.inner.Status()
	}
	if provider, ok := w.ResponseWriter.(interface{ Status() int }); ok {
		return provider.Status()
	}
	if w.headerSet || w.wroteHeader {
		return w.statusCode
	}
	return http.StatusOK
}

// Hijack 透传 WebSocket 等连接劫持能力。
func (w *CompressionResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.hijackResponse()
}

// hijackResponse 只允许尚未开始最终响应的连接转移，避免丢弃压缩缓冲或半截压缩流。
func (w *CompressionResponseWriter) hijackResponse() (net.Conn, *bufio.ReadWriter, error) {
	if w == nil || w.closed || w.headerSet || w.wroteHeader || w.buffer.Len() > 0 || w.pooledWriter != nil {
		return nil, nil, ErrResponseBoundaryCrossed
	}
	connection, readWriter, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	w.closed = true
	return connection, readWriter, nil
}

// Push 透传 HTTP/2 Server Push 能力。
func (w *CompressionResponseWriter) Push(target string, options *http.PushOptions) error {
	return w.pushResponse(target, options)
}

func (w *CompressionResponseWriter) pushResponse(target string, options *http.PushOptions) error {
	if w == nil || w.closed {
		return ErrResponseBoundaryCrossed
	}
	return pushThroughResponseWriter(w.ResponseWriter, target, options)
}

type acceptEncodingPreferences struct {
	qualities map[string]float64
	wildcard  float64
}

// parseAcceptEncodingFields 在分配合并缓冲前校验所有字段及分隔逗号的总大小。
func parseAcceptEncodingFields(values []string) acceptEncodingPreferences {
	if len(values) == 0 || len(values) > maxAcceptEncodingEntries {
		return acceptEncodingPreferences{}
	}
	if len(values) == 1 {
		return parseAcceptEncoding(values[0])
	}
	total := len(values) - 1
	for _, value := range values {
		if len(value) > maxAcceptEncodingBytes-total {
			return acceptEncodingPreferences{}
		}
		total += len(value)
	}
	return parseAcceptEncoding(strings.Join(values, ","))
}

func negotiateContentEncoding(header string) string {
	return parseAcceptEncoding(header).preferredCompression()
}

func parseAcceptEncoding(header string) acceptEncodingPreferences {
	if len(header) > maxAcceptEncodingBytes {
		return acceptEncodingPreferences{}
	}
	items := strings.Split(header, ",")
	if len(items) > maxAcceptEncodingEntries {
		return acceptEncodingPreferences{}
	}
	qualities := make(map[string]float64)
	wildcardQuality := -1.0
	for _, item := range items {
		parts := strings.Split(item, ";")
		name := strings.ToLower(strings.TrimSpace(parts[0]))
		if name == "" {
			continue
		}
		quality := 1.0
		valid := true
		qualityFound := false
		for _, parameter := range parts[1:] {
			keyValue := strings.SplitN(strings.TrimSpace(parameter), "=", 2)
			if len(keyValue) != 2 || !strings.EqualFold(strings.TrimSpace(keyValue[0]), "q") {
				continue
			}
			if qualityFound {
				valid = false
				break
			}
			qualityFound = true
			parsed, err := strconv.ParseFloat(strings.TrimSpace(keyValue[1]), 64)
			if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) || parsed < 0 || parsed > 1 {
				valid = false
				break
			}
			quality = parsed
		}
		if !valid {
			quality = 0
		}
		if name == "*" {
			wildcardQuality = quality
			continue
		}
		if previous, exists := qualities[name]; !exists || quality > previous {
			qualities[name] = quality
		}
	}

	return acceptEncodingPreferences{qualities: qualities, wildcard: wildcardQuality}
}

func (p acceptEncodingPreferences) quality(coding string) float64 {
	if p.qualities == nil {
		return -1
	}
	if quality, exists := p.qualities[coding]; exists {
		return quality
	}
	return p.wildcard
}

func (p acceptEncodingPreferences) preferredCompression() string {
	if p.qualities == nil {
		return ""
	}
	selected := ""
	selectedQuality := 0.0
	for _, encoding := range []string{"zstd", "br", "gzip", "deflate"} {
		quality := p.quality(encoding)
		if quality > selectedQuality {
			selected = encoding
			selectedQuality = quality
		}
	}
	return selected
}

func headerTokenContains(value, target string) bool {
	for _, token := range strings.Split(value, ",") {
		if strings.EqualFold(strings.TrimSpace(token), target) {
			return true
		}
	}
	return false
}

func addVaryHeader(header http.Header, value string) {
	for _, existing := range header.Values("Vary") {
		if headerTokenContains(existing, value) || headerTokenContains(existing, "*") {
			return
		}
	}
	header.Add("Vary", value)
}
