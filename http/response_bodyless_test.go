package http

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

// 普通响应、标准处理器与流回调必须保留相同的无实体状态，压缩延迟提交也不能泄漏正文。
func TestBodylessStatusAcrossHandlers(t *testing.T) {
	for _, code := range []int{http.StatusNoContent, http.StatusResetContent, http.StatusNotModified} {
		for _, threshold := range []int{0, 1, 1024} {
			t.Run(fmt.Sprintf("%d/压缩阈值%d", code, threshold), func(t *testing.T) {
				app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": threshold != 0, "min_size": threshold})
				router := mustHTTPRoute(t, app)
				write := func(w http.ResponseWriter) error {
					w.WriteHeader(code)
					if n, err := w.Write(nil); n != 0 || err != nil {
						t.Errorf("空写入出错，字节=%d，错误=%v", n, err)
					}
					const content = "不能发送的正文"
					n, err := io.WriteString(w, content)
					if threshold <= len(content) && (n != 0 || !errors.Is(err, http.ErrBodyNotAllowed)) {
						t.Errorf("应拒绝实体，字节=%d，错误=%v", n, err)
					}
					return err
				}
				if _, err := router.Get("/plain", func(*fwcontext.Request) *fwcontext.Response {
					return fwcontext.NewResponse().Code(code).Content("不能发送的正文")
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := router.Get("/handler", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_ = write(w)
				})); err != nil {
					t.Fatal(err)
				}
				if _, err := router.Get("/stream", func(*fwcontext.Request) *fwcontext.Response {
					return fwcontext.NewResponse().Stream(func(out io.Writer) error {
						return write(out.(http.ResponseWriter))
					})
				}); err != nil {
					t.Fatal(err)
				}
				handler := newTestHTTPHandler(t, app)
				for _, path := range []string{"/plain", "/handler", "/stream"} {
					request := httptest.NewRequest(http.MethodGet, path, nil)
					request.Header.Set("Accept-Encoding", "gzip, identity;q=0")
					recorder := httptest.NewRecorder()
					handler.ServeHTTP(recorder, request)
					if recorder.Code != code || recorder.Body.Len() != 0 || recorder.Header().Get("Content-Encoding") != "" {
						t.Errorf("%s 响应错误，状态=%d，正文=%q，头=%v", path, recorder.Code, recorder.Body.String(), recorder.Header())
					}
				}
			})
		}
	}
}

// 独立使用公开写入器时没有宿主追踪器，也不能把无实体状态的正文交给底层。
func TestBodylessStatusWithoutHost(t *testing.T) {
	for _, code := range []int{http.StatusNoContent, http.StatusResetContent, http.StatusNotModified} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			recorder := httptest.NewRecorder()
			response := fwcontext.NewResponse().Stream(func(out io.Writer) error {
				out.(http.ResponseWriter).WriteHeader(code)
				_, err := io.WriteString(out, "不能发送的正文")
				return err
			})
			if err := response.Send(recorder); !errors.Is(err, http.ErrBodyNotAllowed) || recorder.Code != code || recorder.Body.Len() != 0 {
				t.Errorf("流回调未拒绝实体，状态=%d，正文=%q，错误=%v", recorder.Code, recorder.Body.String(), err)
			}
			recorder = httptest.NewRecorder()
			writer := NewCompressionResponseWriter(recorder, nil, 1, nil)
			writer.WriteHeader(code)
			n, err := io.WriteString(writer, "不能发送的正文")
			if n != 0 || !errors.Is(err, http.ErrBodyNotAllowed) || recorder.Code != code || recorder.Body.Len() != 0 {
				t.Errorf("独立压缩器未拒绝实体，状态=%d，正文=%q，错误=%v", recorder.Code, recorder.Body.String(), err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
