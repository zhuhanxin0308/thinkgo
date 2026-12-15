package httpwriter

import "net/http"

// MaxLayers 沿用框架响应链的层数上限，限制外部透明包装器中的循环和异常深度。
const MaxLayers = 16

// AllowsBody 统一普通响应、流式写入和压缩协商对最终状态的正文限制。
func AllowsBody(status int) bool {
	return status >= http.StatusOK && status != http.StatusNoContent && status != http.StatusResetContent && status != http.StatusNotModified
}

// BodylessWriter 允许空写入，对非空正文返回可辨认的协议拒写，保留已提交的状态。
type BodylessWriter struct{}

func (BodylessWriter) Write(body []byte) (int, error) {
	if len(body) == 0 {
		return 0, nil
	}
	return 0, RefuseWrite(http.ErrBodyNotAllowed)
}

// Flush 按标准控制器的错误优先顺序刷新，同时限制外部包装链并保留框架提交边界。
func Flush(writer http.ResponseWriter) error {
	for depth := 0; writer != nil && depth < MaxLayers; depth++ {
		switch current := writer.(type) {
		case interface{ FlushError() error }:
			return current.FlushError()
		case http.Flusher:
			current.Flush()
			return nil
		case interface{ FrameworkResponseWriter() http.ResponseWriter }:
			writer = current.FrameworkResponseWriter()
		case interface{ Unwrap() http.ResponseWriter }:
			writer = current.Unwrap()
		default:
			return http.ErrNotSupported
		}
	}
	return http.ErrNotSupported
}
