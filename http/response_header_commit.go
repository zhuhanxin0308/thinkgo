package http

import (
	"iter"
	"net/http"
	"slices"
	"strings"

	"golang.org/x/net/http/httpguts"
)

// Header 交给业务的映射在请求内保持稳定；即使被终结回调保存，也不会与网络层共享可变切片。
func (w *statusTrackingResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = w.ResponseWriter.Header().Clone()
		w.syncedHeader = w.header.Clone()
	}
	return w.header
}

// 两层可以各自保存可变的 Header。在同步边界比较独立基线，保留字段存在性、空值和切片内容。
func sameHeaderField(first, second http.Header, key string) bool {
	a, presentA := first[key]
	b, presentB := second[key]
	return presentA == presentB && (a == nil) == (b == nil) && slices.Equal(a, b)
}

func changedHeaderFields(before, after http.Header) iter.Seq[string] {
	return func(yield func(string) bool) {
		for key := range before {
			if _, present := after[key]; !present && !yield(key) {
				return
			}
		}
		for key := range after {
			if !sameHeaderField(before, after, key) && !yield(key) {
				return
			}
		}
	}
}

func copyHeaderField(target, source http.Header, key string) {
	if values, present := source[key]; present {
		target[key] = slices.Clone(values)
	} else {
		delete(target, key)
	}
}

// 宿主修改的字段在下一次提交或尾部发布前可见。同一字段两端都有改动时，业务提交值优先。
func (w *statusTrackingResponseWriter) readNativeHeaders() {
	if w.header == nil {
		return
	}
	native := w.ResponseWriter.Header()
	for key := range changedHeaderFields(w.syncedHeader, native) {
		if sameHeaderField(w.header, w.syncedHeader, key) {
			copyHeaderField(w.header, native, key)
		}
		copyHeaderField(w.syncedHeader, native, key)
	}
}

// 回滚以当前两端的字段为界；替代响应不得再次读入已经丢弃的原实体元数据。
func (w *statusTrackingResponseWriter) clearDraftHeaders() http.Header {
	w.readNativeHeaders()
	header := w.Header()
	clear(header)
	return header
}

// beginTerminal 先关闭业务写入。后台监督超时后不得首次访问已归还的传输层，即使从未提交状态行。
func (w *statusTrackingResponseWriter) beginTerminal(supervised bool) {
	switch w.state {
	case responseStateHijacked:
		if supervised && w.header == nil {
			w.header = make(http.Header)
		}
		return
	case responseStateFinalCommitted:
		w.state = responseStateTerminal
	default:
		w.state = responseStateAbandoned
	}
	if supervised {
		w.Header()
	}
}

// publishHeaders 在每个信息响应和最终状态行前发布业务头，保留字段删除及非规范拼写。
func (w *statusTrackingResponseWriter) publishHeaders() {
	if w.header == nil {
		return
	}
	w.readNativeHeaders()
	target := w.ResponseWriter.Header()
	for key := range changedHeaderFields(w.syncedHeader, w.header) {
		copyHeaderField(target, w.header, key)
		copyHeaderField(w.syncedHeader, w.header, key)
	}
	clear(w.trailerFields)
	for line := range responseFieldValues(w.header, "Trailer") {
		for field := range strings.SplitSeq(line, ",") {
			key := http.CanonicalHeaderKey(strings.TrimSpace(field))
			if key != "" && httpguts.ValidTrailerHeader(key) {
				w.trackTrailer(key)
			}
		}
	}
}

func (w *statusTrackingResponseWriter) trackTrailer(key string) {
	if w.trailerFields == nil {
		w.trailerFields = make(map[string]struct{})
	}
	w.trailerFields[key] = struct{}{}
}

// publishTrailers 只同步业务拥有的尾字段，不改写已经提交的普通头或底层中间件的尾字段。
func (w *statusTrackingResponseWriter) publishTrailers() {
	if w.header == nil {
		return
	}
	target := w.ResponseWriter.Header()
	for key := range changedHeaderFields(w.syncedHeader, w.header) {
		if _, declared := w.trailerFields[key]; declared || strings.HasPrefix(key, http.TrailerPrefix) {
			copyHeaderField(target, w.header, key)
			copyHeaderField(w.syncedHeader, w.header, key)
		}
	}
}

// publishResponseTrailers 只有获得业务头映射的独占访问时，才可核对摘要和向传输层发布尾字段。
func (state *requestServeState) publishResponseTrailers() error {
	w := state.statusWriter
	if w.state != responseStateTerminal {
		return nil
	}
	w.readNativeHeaders()
	if err := w.finalTransportError(); err != nil {
		state.abortResponse = true
		return err
	}
	if !state.abortResponse {
		w.publishTrailers()
	}
	return nil
}
