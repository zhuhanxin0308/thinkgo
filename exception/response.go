package exception

import (
	"fmt"
	"net/http"
	"net/http/httptest"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/cleanup"
)

// ReportAndRender 统一异常上报和渲染顺序，并将处理器自身的 panic 交回宿主处理。
func ReportAndRender(handler Handler, writer http.ResponseWriter, request *http.Request, recovered any) error {
	if handler == nil {
		handler = &Handle{}
	}
	if request == nil {
		request = httptest.NewRequest(http.MethodGet, "http://localhost/", nil)
	}
	return cleanup.Catch(func() error {
		handler.Report(recovered)
		return handler.Render(writer, request, recovered)
	}, func(nested any) error {
		if cause, ok := nested.(error); ok {
			return fmt.Errorf("异常渲染 panic: %w", cause)
		}
		return fmt.Errorf("异常渲染 panic: %v", nested)
	})
}

// RenderResponse 先在内存中完成渲染；任何失败都丢弃部分实体和响应头，返回安全的 500。
func RenderResponse(handler Handler, request *http.Request, recovered any) (*fwcontext.Response, error) {
	recorder := httptest.NewRecorder()
	if err := ReportAndRender(handler, finalResponseRecorder{recorder}, request, recovered); err != nil {
		return InternalServerErrorResponse(), err
	}
	return ResponseFromRecorder(recorder), nil
}

type finalResponseRecorder struct{ *httptest.ResponseRecorder }

func (recorder finalResponseRecorder) WriteHeader(status int) {
	// 内存响应只传递最终提交，临时提示保留可修改的头；101 仍进入原有协议升级限制。
	if status >= http.StatusContinue && status < http.StatusOK && status != http.StatusSwitchingProtocols {
		return
	}
	recorder.ResponseRecorder.WriteHeader(status)
}

// ResponseFromRecorder 将标准 HTTP 渲染结果适配为框架响应，协议级头由 HTTP 宿主管理。
func ResponseFromRecorder(recorder *httptest.ResponseRecorder) *fwcontext.Response {
	if recorder == nil {
		return InternalServerErrorResponse()
	}
	result := recorder.Result()
	response := fwcontext.NewResponse().Code(result.StatusCode)
	for key, values := range result.Header {
		if IsHostManagedHeader(key) {
			continue
		}
		for index, value := range values {
			if index == 0 {
				response.Header(key, value)
			} else {
				response.AddHeader(key, value)
			}
		}
	}
	if recorder.Body != nil {
		response.Content(recorder.Body.String())
	}
	return response
}

// IsHostManagedHeader 标记不能从内存渲染器复制到最终连接的协议级响应头。
func IsHostManagedHeader(name string) bool {
	switch http.CanonicalHeaderKey(name) {
	case "Connection", "Content-Length", "Keep-Alive", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade":
		return true
	default:
		return false
	}
}

// InternalServerErrorResponse 提供不含异常细节的统一兜底响应。
func InternalServerErrorResponse() *fwcontext.Response {
	return fwcontext.NewResponse().
		Header("Content-Type", "text/plain; charset=utf-8").
		Header("X-Content-Type-Options", "nosniff").
		Code(http.StatusInternalServerError).
		Content(http.StatusText(http.StatusInternalServerError))
}
