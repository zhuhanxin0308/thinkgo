package http

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3"
	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/exception"
	"github.com/zhuhanxin0308/thinkgo/v3/route"
)

type actionDependencyRecorder struct{ reported error }

func (recorder *actionDependencyRecorder) Report(value any) { recorder.reported, _ = value.(error) }

// 真实业务处理器可以通过 As 透明转交异常，且无需提供 Unwrap。
type actionDependencyAdapter struct{ error }

func (adapter actionDependencyAdapter) As(target any) bool { return errors.As(adapter.error, target) }

func (*actionDependencyRecorder) Render(w http.ResponseWriter, r *http.Request, value any) error {
	return (&exception.Handle{}).Render(w, r, actionDependencyAdapter{value.(error)})
}

func TestActionDependencyFactoryErrorAcrossHandlers(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]interface{}{"enable": false})
	host := newTestHTTPHandler(t, app)
	recorder := &actionDependencyRecorder{}
	host.exception = recorder
	full := reflect.TypeFor[businessRepository]().String()
	private := exception.NewBusinessException(123, "数据源初始化失败").WithStatus(http.StatusConflict)
	if err := app.BindFactory(full, func() (businessRepository, error) { return nil, private }); err != nil {
		t.Fatal(err)
	}
	shortCalls := 0
	if err := app.BindFactory("businessRepository", func() businessRepository {
		shortCalls++
		return &memoryBusinessRepository{}
	}); err != nil {
		t.Fatal(err)
	}
	if err := app.BindFactory("Repository", func() any { return &repositoryController{} }); err != nil {
		t.Fatal(err)
	}
	callback := func(repository businessRepository) string { return repository.UserName() }
	jsonHandler, err := route.NewJSONHandler(callback, http.StatusOK)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []any{"Repository@Show", callback, jsonHandler} {
		registered, err := route.NewRouter().Get("/users", target)
		if err != nil {
			t.Fatal(err)
		}
		for _, scoped := range []bool{false, true} {
			raw := httptest.NewRequest(http.MethodGet, "/users", nil)
			raw.Header.Set("Accept", "application/json")
			req := fwcontext.MustNewRequest(raw)
			if scoped {
				scope, err := app.NewScope()
				if err != nil {
					t.Fatal(err)
				}
				req = fwcontext.MustNewRequest(raw, fwcontext.WithServiceScope(scope, scope))
				t.Cleanup(func() {
					if err := scope.Close(); err != nil {
						t.Error(err)
					}
				})
			}
			recorder.reported = nil
			res := host.dispatch(registered, req)
			if res.GetStatus() != http.StatusInternalServerError || strings.Contains(string(res.GetBody()), private.Message) {
				t.Errorf("构造失败响应错误: %T scoped=%t status=%d body=%q", target, scoped, res.GetStatus(), res.GetBody())
			}
			var business *exception.BusinessException
			if !errors.Is(recorder.reported, private) || !errors.As(recorder.reported, &business) || business != private {
				t.Errorf("上报丢失构造原因: %T scoped=%t err=%v", target, scoped, recorder.reported)
			}
		}
	}
	if shortCalls != 0 {
		t.Errorf("完整名称绑定失败后调用了短名工厂 %d 次", shortCalls)
	}
}

type actionDependencyResolver func(string) (any, error)

func (resolver actionDependencyResolver) Make(name string, _ ...any) (any, error) { return resolver(name) }
func (actionDependencyResolver) Close() error                                     { return nil }

func TestActionDependencyFallbackRequiresDirectMissingName(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]interface{}{"enable": false})
	host := newTestHTTPHandler(t, app)
	target := reflect.TypeFor[businessRepository]()
	unknown := errors.New("第三方解析失败")
	other := framework.NewContainer()
	_, differentName := other.Make("secondary")
	var typedNil *memoryBusinessRepository
	for _, test := range []struct {
		name    string
		value   any
		result  error
		wantErr error
	}{
		{"直接缺失", nil, framework.ErrServiceNotBound, nil},
		{"其他名称缺失", nil, differentName, differentName},
		{"内部缺失", nil, fmt.Errorf("依赖: %w", framework.ErrServiceNotBound), framework.ErrServiceNotBound},
		{"第三方不透明错误", nil, unknown, unknown},
		{"解析器报告作用域故障", nil, fwcontext.ErrRequestServiceScopeUnavailable, fwcontext.ErrRequestServiceScopeUnavailable},
		{"空实例", nil, nil, framework.ErrServiceUnavailable},
		{"类型化空实例", typedNil, nil, framework.ErrServiceUnavailable},
		{"类型错误", "unexpected", nil, framework.ErrServiceTypeMismatch},
	} {
		t.Run(test.name, func(t *testing.T) {
			shortCalls := 0
			resolver := actionDependencyResolver(func(name string) (any, error) {
				if name == target.String() {
					return test.value, test.result
				}
				shortCalls++
				return &memoryBusinessRepository{}, nil
			})
			req := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/", nil), fwcontext.WithServiceScope(resolver, resolver))
			service, err := host.resolveControllerActionService(req, target)
			if test.wantErr == nil {
				if err != nil || shortCalls != 1 || !service.IsValid() {
					t.Fatalf("直接缺失未解析短名: %v %v %d", service, err, shortCalls)
				}
				return
			}
			if shortCalls != 0 || !errors.Is(err, test.wantErr) {
				t.Fatalf("错误回退或丢失原因: short=%d err=%v want=%v", shortCalls, err, test.wantErr)
			}
		})
	}
}

func TestCleanedRequestDoesNotConstructApplicationDependency(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]interface{}{"enable": false})
	host := newTestHTTPHandler(t, app)
	target := reflect.TypeFor[businessRepository]()
	rootCalls := 0
	if err := app.BindFactory(target.String(), func() businessRepository {
		rootCalls++
		return &memoryBusinessRepository{}
	}); err != nil {
		t.Fatal(err)
	}
	scope, err := app.NewScope()
	if err != nil {
		t.Fatal(err)
	}
	req := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/", nil), fwcontext.WithServiceScope(scope, scope))
	if err := req.Cleanup(); err != nil {
		t.Fatal(err)
	}
	_, err = host.resolveControllerActionService(req, target)
	if !errors.Is(err, fwcontext.ErrRequestServiceScopeUnavailable) || !errors.Is(err, fwcontext.ErrRequestCleaned) || rootCalls != 0 {
		t.Fatalf("请求清理后错误地重建服务: err=%v rootCalls=%d", err, rootCalls)
	}
}
