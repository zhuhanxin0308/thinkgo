package exception

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 模拟仅向已公开的具体异常类型提供 As 的第三方适配器。
type concreteBusinessAdapter struct{ error }

func (adapter concreteBusinessAdapter) As(target any) bool {
	if _, ok := target.(**BusinessException); !ok {
		return false
	}
	return errors.As(adapter.error, target)
}

func TestNestedExceptionsHonorOutermostClassification(t *testing.T) {
	business := NewBusinessException(101, "业务冲突").WithStatus(http.StatusConflict)
	internal := NewHttpException(http.StatusInternalServerError, "动作依赖不可用")
	withCause, ok := any(internal).(interface{ WithCause(error) *HttpException })
	if !ok {
		t.Fatal("HTTP 异常无法保留内部构造错误")
	}
	failure := withCause.WithCause(business)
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
