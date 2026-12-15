package resource_test

import (
	"errors"
	"net/http"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/middleware"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
	"github.com/zhuhanxin0308/thinkgo/v3/route"
)

// 仅有单条提交能力的第三方门面不能承诺整批注册。
type singleOnly struct{ openapi.RouteRegistrar }

func TestCRUDRegistrationAtomic(t *testing.T) {
	for _, mode := range []string{"handler", "route", "operation", "single"} {
		t.Run(mode, func(t *testing.T) {
			reg, err := openapi.NewRegistry(openapi3.Info{Title: "商品", Version: "1"})
			if err != nil {
				t.Fatal(err)
			}
			r := route.NewRouter()
			var target openapi.RouteRegistrar = r
			h := itemHandlers
			var want error
			switch mode {
			case "handler":
				h.Delete = nil
				want = route.ErrInvalidRouteHandler
			case "route":
				if _, err = r.Delete("/items/:id", func() {}); err != nil {
					t.Fatal(err)
				}
				want = route.ErrDuplicateRoute
			case "operation":
				if err = openapi.Handle(r, reg, openapi.Operation{Method: http.MethodGet, Path: "/other", OperationID: "Item.delete"}, func() string { return "ok" }); err != nil {
					t.Fatal(err)
				}
				want = openapi.ErrDuplicateOperationID
			case "single":
				target = singleOnly{r}
				want = openapi.ErrUnsupportedRoute
			}
			if err = items.Register(target, reg, h); !errors.Is(err, want) {
				t.Fatalf("期望 %v，实际 %v", want, err)
			}
			// 路由冲突后复用注册表，契约冲突后复用路由器，证明前四项均未泄漏。
			switch mode {
			case "route":
				existing, e := r.Routes()
				if e != nil || len(existing) != 1 || existing[0].Method != http.MethodDelete {
					t.Fatalf("已有路由被修改 %v %v", existing, e)
				}
				r = route.NewRouter()
			case "operation":
				doc, e := reg.JSON(t.Context())
				if e != nil {
					t.Fatal(e)
				}
				spec, e := openapi3.NewLoader().LoadFromData(doc)
				if e != nil || spec.Paths.Len() != 1 || spec.Paths.Value("/other") == nil || len(spec.Components.Schemas) != 0 {
					t.Fatalf("已有契约被修改 %s %v", doc, e)
				}
				reg, err = openapi.NewRegistry(openapi3.Info{Title: "商品", Version: "1"})
				if err != nil {
					t.Fatal(err)
				}
			}
			if err = items.Register(r, reg, itemHandlers); err != nil {
				t.Fatalf("纠正后不能重新注册 %v", err)
			}
			if err = reg.ValidateRouter(r, "/items"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// 旧门面只重写单条注册，不能自动通过方法提升绕过分组前缀。
type prefixedRegistrar struct{ *route.Router }

func (r *prefixedRegistrar) AddWithCommit(method, path string, handler route.HandlerFunc, commit func(route.RouteInfo) error, handlers ...middleware.Handler) (*route.Route, error) {
	return r.Router.AddWithCommit(method, "/v1"+path, handler, commit, handlers...)
}

func TestCRUDRejectsImplicitBatch(t *testing.T) {
	r := &prefixedRegistrar{route.NewRouter()}
	reg, err := openapi.NewRegistry(openapi3.Info{Title: "商品", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := openapi.Handle(r, reg, openapi.Operation{Method: http.MethodGet, Path: "/first", OperationID: "first"}, func() string { return "ok" }); err != nil {
		t.Fatal(err)
	}
	if err := items.Register(r, reg, itemHandlers); !errors.Is(err, openapi.ErrUnsupportedRoute) {
		t.Fatalf("意外接受未声明批量语义的包装器 %v", err)
	}
	routes, err := r.Routes()
	if err != nil || len(routes) != 1 || routes[0].Path != "/v1/first" {
		t.Fatalf("原注册结果已变化 %v %v", routes, err)
	}
	if err := reg.ValidateRouter(r.Router, "/"); err != nil {
		t.Fatal(err)
	}
}
