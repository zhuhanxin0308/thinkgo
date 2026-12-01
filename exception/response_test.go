package exception

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

type renderCallback func(http.ResponseWriter) error

func (renderCallback) Report(any) {}

func (render renderCallback) Render(w http.ResponseWriter, _ *http.Request, _ any) error {
	return render(w)
}

func TestRenderResponseCommitsFinalHeadersAfterHints(t *testing.T) {
	for _, test := range []struct {
		name  string
		hints []int
	}{
		{"直接提交", nil},
		{"提前提示", []int{http.StatusEarlyHints}},
		{"多个临时状态", []int{http.StatusProcessing, http.StatusEarlyHints}},
	} {
		t.Run(test.name, func(t *testing.T) {
			response, err := RenderResponse(renderCallback(func(w http.ResponseWriter) error {
				w.Header().Set("Link", "</pending.css>")
				for _, hint := range test.hints {
					w.WriteHeader(hint)
				}
				w.Header().Del("Link")
				w.Header().Set("X-Order", "final")
				w.WriteHeader(http.StatusUnprocessableEntity)
				w.Header().Set("X-Order", "late")
				_, err := io.WriteString(w, "invalid order")
				return err
			}), nil, "订单错误")
			if err != nil || response.GetStatus() != http.StatusUnprocessableEntity || string(response.GetBody()) != "invalid order" ||
				response.GetHeader("Link") != "" || response.GetHeader("X-Order") != "final" {
				t.Fatalf("最终响应错误：状态=%d，头=%v，正文=%q，错误=%v", response.GetStatus(), response.Headers(), response.GetBody(), err)
			}
		})
	}
}

func TestRenderResponseImplicitFinalAndProtocolSwitch(t *testing.T) {
	for _, test := range []struct {
		name   string
		render renderCallback
		want   int
	}{
		{"仅有临时状态", func(w http.ResponseWriter) error {
			w.WriteHeader(http.StatusEarlyHints)
			return nil
		}, http.StatusOK},
		{"刷新提交默认状态", func(w http.ResponseWriter) error {
			w.WriteHeader(http.StatusEarlyHints)
			w.(http.Flusher).Flush()
			w.WriteHeader(http.StatusConflict)
			return nil
		}, http.StatusOK},
		{"内存响应不支持协议升级", func(w http.ResponseWriter) error {
			w.WriteHeader(http.StatusSwitchingProtocols)
			w.WriteHeader(http.StatusConflict)
			return nil
		}, http.StatusInternalServerError},
	} {
		t.Run(test.name, func(t *testing.T) {
			response, err := RenderResponse(test.render, nil, "订单错误")
			if err != nil || response.GetStatus() != test.want {
				t.Fatalf("状态=%d，期望=%d，错误=%v", response.GetStatus(), test.want, err)
			}
		})
	}
}

type failingResponseHandler struct {
	reports int
	failure error
	panicOn string
}

func (handler *failingResponseHandler) Report(any) {
	handler.reports++
	if handler.panicOn == "report" {
		panic(handler.failure)
	}
}

func (handler *failingResponseHandler) Render(writer http.ResponseWriter, _ *http.Request, _ any) error {
	writer.Header().Set("X-Partial", "private")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write([]byte("private details"))
	if handler.panicOn == "render" {
		if handler.failure == nil {
			panic(nil)
		}
		panic("render failed")
	}
	return handler.failure
}

func TestRenderResponseDiscardsNilPanicOutput(t *testing.T) {
	t.Setenv("GODEBUG", os.Getenv("GODEBUG")+",panicnil=1")
	for _, phase := range []string{"report", "render"} {
		handler := &failingResponseHandler{panicOn: phase}
		resp, err := RenderResponse(handler, nil, "原始异常")
		if err == nil || handler.reports != 1 || resp.GetStatus() != http.StatusInternalServerError ||
			resp.GetHeader("X-Partial") != "" || string(resp.GetBody()) != http.StatusText(http.StatusInternalServerError) {
			t.Fatalf("%s 阶段异常后错误响应不完整：结果=%v，错误=%v", phase, resp, err)
		}
	}
}

// TestRenderResponseDiscardsFailedOutput 验证渲染返回错误与上报、渲染 panic 均不能发布部分成功响应。
func TestRenderResponseDiscardsFailedOutput(t *testing.T) {
	for _, phase := range []string{"", "report", "render"} {
		t.Run("failure_"+phase, func(t *testing.T) {
			failure := errors.New("private renderer failure")
			handler := &failingResponseHandler{failure: failure, panicOn: phase}
			response, err := RenderResponse(handler, nil, errors.New("business failure"))
			if err == nil || phase != "render" && !errors.Is(err, failure) {
				t.Fatalf("渲染失败原因没有保留: %v", err)
			}
			if response.GetStatus() != http.StatusInternalServerError || string(response.GetBody()) != http.StatusText(http.StatusInternalServerError) {
				t.Fatalf("渲染失败泄露了部分输出: %d %s", response.GetStatus(), response.GetBody())
			}
			if response.GetHeader("X-Partial") != "" || handler.reports != 1 {
				t.Fatal("失败响应保留了部分头或重复上报")
			}
		})
	}
}

// TestResponseAdapterPreservesApplicationHeaders 验证业务响应头保留多值，协议级响应头由宿主重建。
func TestResponseAdapterPreservesApplicationHeaders(t *testing.T) {
	recorder := httptest.NewRecorder()
	recorder.Header().Add("Set-Cookie", "a=1")
	recorder.Header().Add("Set-Cookie", "b=2")
	recorder.Header().Set("Content-Length", "999")
	recorder.Header().Set("Transfer-Encoding", "chunked")
	recorder.WriteHeader(http.StatusForbidden)
	recorder.Header().Set("Set-Cookie", "late=1")
	recorder.Header().Set("X-After-Commit", "late")
	_, _ = recorder.WriteString("denied")
	response := ResponseFromRecorder(recorder)
	if response.GetStatus() != http.StatusForbidden || string(response.GetBody()) != "denied" {
		t.Fatal("适配器改变了异常状态或正文")
	}
	if response.GetHeader("Content-Length") != "" || response.GetHeader("Transfer-Encoding") != "" {
		t.Fatal("适配器复制了由连接宿主管理的响应头")
	}
	if response.GetHeader("X-After-Commit") != "" {
		t.Fatal("适配器复制了提交后修改的头")
	}
	if values := response.Headers().Values("Set-Cookie"); len(values) != 2 {
		t.Fatalf("适配器丢失多值 Cookie: %v", values)
	}
	if ResponseFromRecorder(nil).GetStatus() != http.StatusInternalServerError {
		t.Fatal("缺少渲染结果没有返回 500")
	}
}
