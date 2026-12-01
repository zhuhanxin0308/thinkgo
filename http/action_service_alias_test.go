package http

import (
	"fmt"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3"
	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

type shortNameActionResolver struct {
	services map[string]any
}

func (resolver shortNameActionResolver) Make(name string, _ ...any) (any, error) {
	if service, ok := resolver.services[name]; ok {
		return service, nil
	}
	return nil, fmt.Errorf("请求解析器缺少 %s: %w", name, framework.ErrServiceNotBound)
}

func (shortNameActionResolver) Close() error { return nil }

// 第三方仅实现 Make 的解析器可以为直接缺失添加上下文，并使用旧短名提供动作服务。
func TestActionServiceCustomResolverWrappedMissUsesShortName(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]interface{}{"enable": false})
	handler := newTestHTTPHandler(t, app)
	target := reflect.TypeFor[*thinkPHPRouteCallbackService]()
	service := &thinkPHPRouteCallbackService{Prefix: "短名"}
	resolver := shortNameActionResolver{map[string]any{target.Elem().Name(): service}}
	request := fwcontext.MustNewRequest(httptest.NewRequest("GET", "/", nil), fwcontext.WithServiceScope(resolver, resolver))
	t.Cleanup(func() { _ = request.Cleanup() })
	value, err := handler.resolveControllerActionService(request, target)
	if err != nil || !value.IsValid() || value.Interface() != service {
		t.Fatalf("具有直接缺失上下文的第三方解析器未能提供短名实例: %v, %v", value, err)
	}
}
