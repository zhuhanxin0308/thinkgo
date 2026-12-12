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
	private := exception.NewBusinessException(123, "数据源初始化失败").WithStatus(http.StatusConflict)
	if err := app.BindFactory("orders.reader", func() (businessRepository, error) { return nil, private }); err != nil {
		t.Fatal(err)
	}
	shortCalls := 0
	if err := app.BindFactory("businessRepository", func() *memoryBusinessRepository {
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
		t.Errorf("接口工厂失败后调用了同名具体类型工厂 %d 次", shortCalls)
	}
}

type actionDependencyResolver func(string) (any, error)

func (resolver actionDependencyResolver) Make(name string, _ ...any) (any, error) {
	return resolver(name)
}
func (actionDependencyResolver) Close() error { return nil }

func TestActionDependencyIgnoresTypeSpellingAndShortName(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]interface{}{"enable": false})
	target := reflect.TypeFor[businessRepository]()
	calls := 0
	for _, name := range []string{target.String(), target.Name()} {
		if err := app.BindFactory(name, func() any {
			calls++
			return &memoryBusinessRepository{}
		}); err != nil {
			t.Fatal(err)
		}
	}
	host := newTestHTTPHandler(t, app)
	req := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/", nil))
	if _, err := host.resolveControllerActionService(req, target); !errors.Is(err, framework.ErrServiceNotBound) || calls != 0 {
		t.Fatalf("缺少类型声明时尝试按名称解析，错误 %v，调用 %d 次", err, calls)
	}
}

func TestActionDependencyResolvesOnlyDeclaredName(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]interface{}{"enable": false})
	const registered = "orders.reader"
	if err := app.BindFactory(registered, func() businessRepository { return &memoryBusinessRepository{} }); err != nil {
		t.Fatal(err)
	}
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
		{"按注册名解析", &memoryBusinessRepository{}, nil, nil},
		{"直接缺失", nil, framework.ErrServiceNotBound, framework.ErrServiceNotBound},
		{"其他名称缺失", nil, differentName, differentName},
		{"内部缺失", nil, fmt.Errorf("依赖: %w", framework.ErrServiceNotBound), framework.ErrServiceNotBound},
		{"第三方不透明错误", nil, unknown, unknown},
		{"解析器报告作用域故障", nil, fwcontext.ErrRequestServiceScopeUnavailable, fwcontext.ErrRequestServiceScopeUnavailable},
		{"空实例", nil, nil, framework.ErrServiceUnavailable},
		{"类型化空实例", typedNil, nil, framework.ErrServiceUnavailable},
		{"类型错误", "unexpected", nil, framework.ErrServiceTypeMismatch},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			resolver := actionDependencyResolver(func(name string) (any, error) {
				calls++
				if name != registered {
					t.Fatalf("未使用声明的名称，解析了 %q", name)
				}
				return test.value, test.result
			})
			req := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/", nil), fwcontext.WithServiceScope(resolver, resolver))
			service, err := host.resolveControllerActionService(req, target)
			if calls != 1 || !errors.Is(err, test.wantErr) || service.IsValid() != (test.wantErr == nil) {
				t.Fatalf("调用次数、返回值或错误不符：calls=%d service=%v err=%v want=%v", calls, service, err, test.wantErr)
			}
		})
	}
}

func TestActionDependencyUsesTypedScopedFactory(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]interface{}{"enable": false})
	key, err := framework.NewTypedServiceKey[businessRepository]("orders.reader")
	if err != nil {
		t.Fatal(err)
	}
	builds := 0
	if err := framework.BindScopedTyped(app, key, func(*framework.Container) (businessRepository, error) {
		builds++
		return &memoryBusinessRepository{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	host := newTestHTTPHandler(t, app)
	target := reflect.TypeFor[businessRepository]()
	for requestIndex := 1; requestIndex <= 2; requestIndex++ {
		scope, err := app.NewScope()
		if err != nil {
			t.Fatal(err)
		}
		request := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/", nil), fwcontext.WithServiceScope(scope, scope))
		for range 2 {
			if _, err := host.resolveControllerActionService(request, target); err != nil || builds != requestIndex {
				t.Fatalf("作用域未正确复用，构造 %d 次，错误 %v", builds, err)
			}
		}
		if err := request.Cleanup(); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.Bind("secondary", func() businessRepository { return &memoryBusinessRepository{} }); err != nil {
		t.Fatal(err)
	}
	request := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/", nil))
	if _, err := host.resolveControllerActionService(request, target); !errors.Is(err, framework.ErrAmbiguousServiceType) {
		t.Fatalf("多个接口实现未拒绝自动注入：%v", err)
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
