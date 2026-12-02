package http

import (
	"maps"
	"net/http"
	"slices"
	"strings"

	"golang.org/x/net/http/httpguts"
)

// Header 交给业务的映射在请求内保持稳定；即使被终结回调保存，也不会与网络层共享可变切片。
func (w *statusTrackingResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = w.ResponseWriter.Header().Clone()
	}
	return w.header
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
	target := w.ResponseWriter.Header()
	clear(target)
	maps.Copy(target, w.header.Clone())
	clear(w.trailerFields)
	for key := range w.header {
		if strings.HasPrefix(key, http.TrailerPrefix) {
			w.trackTrailer(key)
		}
	}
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
	for key := range w.header {
		if strings.HasPrefix(key, http.TrailerPrefix) {
			w.trackTrailer(key)
		}
	}
	if len(w.trailerFields) == 0 {
		return
	}
	target := w.ResponseWriter.Header()
	for key := range w.trailerFields {
		if values, ok := w.header[key]; ok {
			target[key] = slices.Clone(values)
		} else {
			delete(target, key)
		}
	}
}

// publishResponseTrailers 只有获得业务头映射的独占访问时，才可核对摘要和向传输层发布尾字段。
func (state *requestServeState) publishResponseTrailers() error {
	w := state.statusWriter
	if w.state != responseStateTerminal {
		return nil
	}
	if err := w.finalTransportError(); err != nil {
		state.abortResponse = true
		return err
	}
	if !state.abortResponse {
		w.publishTrailers()
	}
	return nil
}
