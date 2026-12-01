package http

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3"
	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/route"
)

type unavailableActionScope struct{}

func (unavailableActionScope) Make(string, ...any) (any, error) {
	return nil, fwcontext.ErrRequestServiceScopeUnavailable
}
func (unavailableActionScope) Close() error { return nil }

func TestControllerDoesNotBypassUnavailableOrClosedRequestScope(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]interface{}{"enable": false})
	host := newTestHTTPHandler(t, app)
	const key = "billing"
	if err := app.Instance(key, "根服务"); err != nil {
		t.Fatal(err)
	}
	probe := unavailableActionScope{}
	request := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/", nil), fwcontext.WithServiceScope(probe, probe))
	for _, closed := range []bool{false, true} {
		if closed {
			if err := request.Cleanup(); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := host.resolveController(request, key); got != nil || !errors.Is(err, fwcontext.ErrRequestServiceScopeUnavailable) {
			t.Errorf("作用域不可用时进入了根容器: closed=%t got=%v err=%v", closed, got, err)
		}
	}
}

// 类型绑定存在时，动作必须收到其真实构建错误，不能静默选中同名备用服务。
func TestActionServicePreservesFactoryFailure(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]interface{}{"enable": false})
	handler := newTestHTTPHandler(t, app)
	target := reflect.TypeFor[*thinkPHPRouteCallbackService]()
	fallback := &thinkPHPRouteCallbackService{Prefix: "备用"}
	if err := app.Instance(target.Elem().Name(), fallback); err != nil {
		t.Fatal(err)
	}
	scope, err := app.NewScope()
	if err != nil {
		t.Fatal(err)
	}
	unscoped := fwcontext.MustNewRequest(httptest.NewRequest("GET", "/", nil))
	scoped := fwcontext.MustNewRequest(httptest.NewRequest("GET", "/", nil), fwcontext.WithServiceScope(scope, scope))
	t.Cleanup(func() { _ = scoped.Cleanup() })
	requests := []*fwcontext.Request{unscoped, scoped}
	for _, req := range requests {
		value, err := handler.resolveControllerActionService(req, target)
		if err != nil || value.Interface() != fallback {
			t.Fatalf("缺少类型绑定时应兼容短名称: %v", err)
		}
	}
	failure := errors.New("本地数据源初始化失败")
	for _, cause := range []error{failure, framework.ErrServiceNotBound, fwcontext.ErrRequestServiceScopeUnavailable} {
		calls := 0
		err := app.BindFactory(target.String(), func() (*thinkPHPRouteCallbackService, error) {
			calls++
			return nil, cause
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, req := range requests {
			got, err := handler.resolveControllerActionService(req, target)
			if got.IsValid() || !errors.Is(err, cause) {
				t.Errorf("动作依赖吞掉了工厂错误 %v: got=%v err=%v", cause, got, err)
			}
		}
		if calls != len(requests) {
			t.Errorf("同一次依赖选择重复执行工厂: %d", calls)
		}
	}
}

func TestActionServiceFailureUsesExceptionBoundaryForAllHandlers(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]interface{}{"enable": false})
	app.DebugMode = false
	host := newTestHTTPHandler(t, app)
	target := reflect.TypeFor[businessRepository]()
	failure := errors.New("本地报表配置有误")
	if err := app.BindFactory(target.String(), func() (businessRepository, error) { return nil, failure }); err != nil {
		t.Fatal(err)
	}
	if err := app.Instance(target.Name(), &memoryBusinessRepository{}); err != nil {
		t.Fatal(err)
	}
	if err := app.Instance("Repository", &repositoryController{}); err != nil {
		t.Fatal(err)
	}
	callback := func(repository businessRepository) string { return repository.UserName() }
	jsonHandler, err := route.NewJSONHandler(callback, http.StatusOK)
	if err != nil {
		t.Fatal(err)
	}
	for _, handler := range []any{"Repository@Show", callback, jsonHandler} {
		registered, err := route.NewRouter().Get("/report", handler)
		if err != nil {
			t.Fatal(err)
		}
		request := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/report", nil))
		response := host.dispatch(registered, request)
		if response.GetStatus() != http.StatusInternalServerError || strings.Contains(string(response.GetBody()), failure.Error()) {
			t.Errorf("%T 未按生产异常合同响应: %d %s", handler, response.GetStatus(), response.GetBody())
		}
	}
}
