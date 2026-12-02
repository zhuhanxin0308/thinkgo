package exception

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

// 模拟仅向已公开的具体异常类型提供 As 的第三方适配器。
type concreteBusinessAdapter struct{ error }

func (adapter concreteBusinessAdapter) As(target any) bool {
	if _, ok := target.(**BusinessException); !ok {
		return false
	}
	return errors.As(adapter.error, target)
}

type classifiedBusinessCause struct {
	concreteBusinessAdapter
	cause error
}

func (adapter classifiedBusinessCause) Unwrap() error { return adapter.cause }

// 该适配器只公开 HTTP 异常，内部原因仍由原异常持有。
type concreteHTTPAdapter struct{ error }

func (adapter concreteHTTPAdapter) As(target any) bool {
	if _, ok := target.(**HttpException); !ok {
		return false
	}
	return errors.As(adapter.error, target)
}

func TestNestedExceptionsHonorOutermostClassification(t *testing.T) {
	business := NewBusinessException(101, "业务冲突").WithStatus(http.StatusConflict)
	internal := NewHttpException(http.StatusInternalServerError, "动作依赖不可用")
	failure := internal.WithCause(business)
	if !errors.Is(failure, business) {
		t.Fatal("HTTP 异常未传播原始业务原因")
	}
	for _, test := range []struct {
		name   string
		err    error
		status int
		class  string
	}{
		{"HTTP包装业务", fmt.Errorf("包装: %w", failure), http.StatusInternalServerError, "HttpException"},
		{"业务包装HTTP", NewBusinessException(102, "业务冲突").WithStatus(http.StatusConflict).WithCause(failure), http.StatusConflict, "BusinessException"},
		{"并列分支按顺序分类", errors.Join(failure, business), http.StatusInternalServerError, "HttpException"},
		{"第三方只转交具体异常", concreteBusinessAdapter{business}, http.StatusConflict, "BusinessException"},
		{"第三方分类先于内部原因", classifiedBusinessCause{concreteBusinessAdapter{business}, internal}, http.StatusConflict, "BusinessException"},
		{"首分支适配业务异常", errors.Join(fmt.Errorf("包装: %w", concreteBusinessAdapter{business}), failure), http.StatusConflict, "BusinessException"},
		{"首分支适配系统异常", errors.Join(concreteHTTPAdapter{failure}, business), http.StatusInternalServerError, "HttpException"},
	} {
		t.Run(test.name, func(t *testing.T) {
			logger := &mockExceptionLogger{}
			handler := &Handle{Log: logger}
			request := httptest.NewRequest(http.MethodGet, "/", nil)
			request.Header.Set("Accept", "application/json")
			writer := httptest.NewRecorder()
			if err := ReportAndRender(handler, writer, request, test.err); err != nil {
				t.Fatal(err)
			}
			if writer.Code != test.status || getErrorType(test.err) != test.class {
				t.Fatalf("异常分类不一致: HTTP=%d 类型=%s", writer.Code, getErrorType(test.err))
			}
			if test.status == http.StatusInternalServerError {
				if strings.Contains(writer.Body.String(), business.Message) || len(logger.errorCalls) != 1 || len(logger.warningCalls) != 0 {
					t.Fatalf("系统故障响应或日志级别错误: %s %#v", writer.Body, logger)
				}
				if cause, _ := logger.errorCalls[0].ctx["cause"].(string); !strings.Contains(cause, business.Message) {
					t.Fatalf("服务端日志丢失内部原因: %q", cause)
				}
			} else if !strings.Contains(writer.Body.String(), business.Message) || len(logger.warningCalls) != 1 {
				t.Fatalf("公开异常响应或日志级别错误: %s %#v", writer.Body, logger)
			}
		})
	}
}

func TestHTTPExceptionRejectsDirectSelfCause(t *testing.T) {
	failure := NewHttpException(http.StatusInternalServerError, "动作依赖不可用")
	if failure.WithCause(failure).Unwrap() != nil {
		t.Fatal("自引用不能成为 HTTP 异常的内部原因")
	}
}

// TestHTTPExceptionPublicJSONFields 验证附加服务端诊断前后，普通 JSON 响应均只编码公开字段。
func TestHTTPExceptionPublicJSONFields(t *testing.T) {
	for _, cause := range []error{nil, errors.New("装配失败")} {
		failure := NewHttpException(http.StatusInternalServerError, "动作依赖不可用").WithCause(cause)
		response := fwcontext.NewResponse().Json(failure)
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(response.GetBody(), &fields); err != nil {
			t.Fatal(err)
		}
		if len(fields) != 3 || fields["StatusCode"] == nil || fields["Message"] == nil || fields["Data"] == nil {
			t.Errorf("HTTP 异常公开 JSON 结构改变: %s", response.GetBody())
		}
	}
}
