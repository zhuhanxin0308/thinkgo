package http

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/route"
)

type querySwitchDependency struct{}

func (*measuredQueryController) Replace(first string, _ *querySwitchDependency, second []string) string {
	return first + "|" + strings.Join(second, ",")
}

type countedQueryStringer func() string

func (s countedQueryStringer) String() string { return s() }

func (*measuredQueryController) Pair(first, second string) string { return first + "|" + second }

func TestQueryBindingRouteValuesPrecedeStrictQueryFailures(t *testing.T) {
	for _, controller := range []bool{false, true} {
		app := newTestHTTPApp(t, t.TempDir(), map[string]interface{}{"enable": false})
		if err := app.BindFactory("Measured", func() interface{} { return &measuredQueryController{} }); err != nil {
			t.Fatal(err)
		}
		var target route.HandlerFunc = (&measuredQueryController{}).Pair
		if controller {
			target = "Measured@Pair"
		}
		matched, err := mustHTTPRoute(t, app).Get("/query/:a/:b", target)
		if err != nil {
			t.Fatal(err)
		}
		handler := newTestHTTPHandler(t, app)
		req := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/query?b=partial&bad=%ZZ", nil))
		req.SetRoute("a", "route")
		if resp := handler.dispatch(matched, req); resp.GetStatus() != http.StatusBadRequest {
			t.Fatalf("非法查询的部分结果不应补全缺失的路由值: %d", resp.GetStatus())
		}
		req.SetRoute("b", "second")
		if resp := handler.dispatch(matched, req); resp.GetStatus() != http.StatusOK || resp.GetContent() != "route|second" {
			t.Fatalf("完整路由值应先于非法查询: %d %q", resp.GetStatus(), resp.GetContent())
		}
	}
}

// 名称只发现一次，取值仍在每个动作形参处执行；中间依赖可替换查询或显式覆盖。
func TestQueryActionReadsCurrentValuesAcrossDependency(t *testing.T) {
	for _, controller := range []bool{false, true} {
		for _, override := range []bool{false, true} {
			app := newTestHTTPApp(t, t.TempDir(), map[string]interface{}{"enable": false})
			if err := app.BindFactory("Measured", func() interface{} { return &measuredQueryController{} }); err != nil {
				t.Fatal(err)
			}
			req := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/query?a=before&b=old", nil))
			before, after := 0, 0
			if override {
				req.WithGet(map[string]any{"a": "before", "b": "old", "unused": countedQueryStringer(func() string { before++; return "unused" })})
			}
			if err := app.BindFactory("querySwitchDependency", func() interface{} {
				if override {
					req.WithGet(map[string]any{"b": []string{"new", "next"}, "unused": countedQueryStringer(func() string { after++; return "unused" })})
				} else {
					req.Raw().URL.RawQuery = "b=new&b=next"
				}
				return &querySwitchDependency{}
			}); err != nil {
				t.Fatal(err)
			}
			handler := newTestHTTPHandler(t, app)
			var target route.HandlerFunc = (&measuredQueryController{}).Replace
			if controller {
				target = "Measured@Replace"
			}
			response := handler.dispatch(routeForDispatchTest(t, target), req)
			if response.GetStatus() != http.StatusOK || response.GetContent() != "before|new,next" {
				t.Errorf("依赖切换查询未生效: controller=%t override=%t response=%q", controller, override, response.GetContent())
			}
			if override && (before != 2 || after != 1) {
				t.Errorf("未绑定键的自定义格式化时点改变: before=%d after=%d", before, after)
			}
		}
	}
}
