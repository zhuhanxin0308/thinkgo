package http

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3"
	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/exception"
	"github.com/zhuhanxin0308/thinkgo/v3/route"
)

// 通过应用装配注册方法清单，确保测试覆盖实际控制器工厂和动作计划缓存。
func newActionHTTPApp(t testing.TB, name string, controller any, actions map[string]framework.ControllerAction) *framework.App {
	t.Helper()
	path := t.TempDir()
	ensureHTTPTestConfigFiles(t, path)
	app := framework.NewConsoleAppUninitialized(path)
	t.Cleanup(func() { _ = app.Close() })
	if err := app.RegisterApplicationComponents(framework.ApplicationComponents{
		Controllers:       map[string]any{name: controller},
		ControllerActions: map[string]map[string]framework.ControllerAction{name: actions},
	}); err != nil {
		t.Fatal(err)
	}
	if err := app.Initialize(); err != nil {
		t.Fatal(err)
	}
	return app
}

type namedActionController struct{}

func (*namedActionController) List(app *framework.App, owner int, req *fwcontext.Request, pageSize int, tagID ...int) (string, error) {
	if app == nil || req == nil {
		return "", fmt.Errorf("未注入应用或请求")
	}
	if pageSize == 0 {
		return "", exception.NewHttpException(http.StatusUnprocessableEntity, "每页数量必须大于零")
	}
	return fmt.Sprintf("%d/%d/%v", owner, pageSize, tagID), nil
}

func (*namedActionController) Blank(_ string) string { return "不应调用" }

func TestControllerActionUsesDeclaredNamesAndSources(t *testing.T) {
	for _, direct := range []bool{false, true} {
		calls := 0
		action := framework.ControllerAction{ParameterNames: []string{"app", "owner", "req", "pageSize", "tagID"}}
		if direct {
			action.Invoke = func(controller any, args []reflect.Value) (any, error) {
				calls++
				return controller.(*namedActionController).List(args[0].Interface().(*framework.App), args[1].Interface().(int),
					args[2].Interface().(*fwcontext.Request), args[3].Interface().(int), args[4].Interface().([]int)...)
			}
		}
		app := newActionHTTPApp(t, "Named", &namedActionController{}, map[string]framework.ControllerAction{"List": action})
		handler := newTestHTTPHandler(t, app)
		for _, tc := range []struct {
			mode, path, query, body string
			status                  int
			want                    string
		}{
			{"get", "/:id", "a=bad&page_size=8&tag_id=9&tag_id=2&id=11", `{"pageSize":5}`, http.StatusOK, "7/8/[9 2]"},
			{"get", "/:id", "pageSize=5&page_size=8&tagID=2&tagID=1", "", http.StatusOK, "7/5/[2 1]"},
			{"get", "/:id", "pageSize=2&extra=1", "", http.StatusOK, "7/2/[]"},
			{"get", "/:id", "a=5&tagID=8", "", http.StatusBadRequest, ""},
			{"get", "/:id", "pageSize=2&pageSize=3", "", http.StatusBadRequest, ""},
			{"get", "/:id", "pageSize=2&bad=%ZZ", "", http.StatusBadRequest, ""},
			{"get", "/:id", "pageSize=2&tagID=3", "", http.StatusOK, "7/2/[3]"},
			{"get", "/:id", "pageSize=2&tagID=9&tagID=bad", "", http.StatusBadRequest, ""},
			{"get", "/:id", "pageSize=0", "", http.StatusUnprocessableEntity, ""},
			{"param", "/:id", "pageSize=9", `{"id":101,"owner":15,"pageSize":3,"tag_id":[4,5]}`, http.StatusOK, "7/3/[4 5]"},
			{"param", "/:pageSize", "", "", http.StatusBadRequest, ""},
			{"param", "/:pageSize", "pageSize=2&tag_id=8", "", http.StatusOK, "7/2/[8]"},
			{"route", "/:id", "pageSize=2", `{"pageSize":5}`, http.StatusBadRequest, ""},
			{"route", "/:id/:size", "tagID=7", "", http.StatusOK, "7/6/[]"},
			{"get", "/:id/:size/:z/:a", "tagID=7", "", http.StatusOK, "7/6/[9 4]"},
			{"get", "/:id/:size/:bad", "", "", http.StatusBadRequest, ""},
		} {
			if err := app.Config().Set("route.action_bind_param", tc.mode); err != nil {
				t.Fatal(err)
			}
			matched, err := route.NewRouter().Post(tc.path, "named/list")
			if err != nil {
				t.Fatal(err)
			}
			raw := httptest.NewRequest(http.MethodPost, "/?"+tc.query, strings.NewReader(tc.body))
			raw.Header.Set("Content-Type", "application/json")
			req := fwcontext.MustNewRequest(raw)
			paths := map[string]any{"id": "7", "pageSize": "7", "size": "6", "z": "9", "a": "4", "bad": "x"}
			for _, name := range matched.ParameterNames() {
				req.SetRoute(name, paths[name])
			}
			before := calls
			resp := handler.dispatch(matched, req)
			if resp.GetStatus() != tc.status || tc.want != "" && resp.GetContent() != tc.want {
				t.Errorf("直接调用=%t，%+v，收到 %d %q", direct, tc, resp.GetStatus(), resp.GetContent())
			}
			if direct && (calls != before) != (tc.status != http.StatusBadRequest) {
				t.Errorf("错误的动作调用次数，%+v，调用前后为 %d 和 %d", tc, before, calls)
			}
		}
	}
}

func TestControllerActionNeverInfersUnnamedQueryKeys(t *testing.T) {
	app := newActionHTTPApp(t, "Named", &namedActionController{}, map[string]framework.ControllerAction{
		"Blank": {ParameterNames: []string{"_"}},
	})
	handler := newTestHTTPHandler(t, app)
	for _, target := range []any{"Named@Blank", "Named@List", func(value string) string { return value }} {
		req := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/?_=1&owner=2&pageSize=3&value=4", nil))
		if resp := handler.dispatch(routeForDispatchTest(t, target), req); resp.GetStatus() != http.StatusBadRequest {
			t.Errorf("未声明查询名的处理器 %v 不应从查询读取值，收到 %d", target, resp.GetStatus())
		}
	}
}

func TestOptionalRouteSlotCannotBeFilledFromQuery(t *testing.T) {
	app := newActionHTTPApp(t, "Full", &fullControllerBindingController{}, map[string]framework.ControllerAction{
		"Optional": {ParameterNames: []string{"name", "count"}},
	})
	handler := newTestHTTPHandler(t, app)
	for _, target := range []any{"Full@Optional", (&fullControllerBindingController{}).Optional} {
		matched, err := route.NewRouter().Get("/:name/:count?", target)
		if err != nil {
			t.Fatal(err)
		}
		req := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/Ada?count=42", nil))
		req.SetRoute("name", "Ada")
		if resp := handler.dispatch(matched, req); resp.GetContent() != "Ada:nil" {
			t.Errorf("查询参数覆盖了缺失的可选路径，收到 %d %q", resp.GetStatus(), resp.GetContent())
		}
	}
}

func (*namedActionController) NilSlice() []string { return nil }
func (*namedActionController) BoxedNil() any      { return []string(nil) }
func (*namedActionController) Empty()             {}

func TestDirectActionPreservesDeclaredNilResponses(t *testing.T) {
	actions := map[string]framework.ControllerAction{
		"NilSlice": {Invoke: func(c any, _ []reflect.Value) (any, error) { return c.(*namedActionController).NilSlice(), nil }},
		"BoxedNil": {Invoke: func(c any, _ []reflect.Value) (any, error) { return c.(*namedActionController).BoxedNil(), nil }},
		"Empty": {Invoke: func(c any, _ []reflect.Value) (any, error) {
			c.(*namedActionController).Empty()
			return nil, nil
		}},
	}
	app := newActionHTTPApp(t, "Direct", &namedActionController{}, actions)
	handler := newTestHTTPHandler(t, app)
	for _, tc := range []struct{ method, body string }{{"NilSlice", ""}, {"BoxedNil", "null"}, {"Empty", ""}} {
		req := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/", nil))
		resp := handler.dispatch(routeForDispatchTest(t, "Direct@"+tc.method), req)
		if resp.GetStatus() != http.StatusOK || string(resp.GetBody()) != tc.body {
			t.Errorf("动作 %s 返回值错误，收到 %d %q", tc.method, resp.GetStatus(), resp.GetBody())
		}
	}
}

func TestAutoRouteControllerNamesAreSharedOnlyWithinPlan(t *testing.T) {
	app := newActionHTTPApp(t, "Measured", &measuredQueryController{}, map[string]framework.ControllerAction{
		"Pair": {ParameterNames: []string{"first", "second"}, Invoke: func(c any, args []reflect.Value) (any, error) {
			return c.(*measuredQueryController).Pair(args[0].Interface().(string), args[1].Interface().(string)), nil
		}},
	})
	router := mustHTTPRoute(t, app)
	if err := router.EnableAutoRoute(true); err != nil {
		t.Fatal(err)
	}
	handler := newTestHTTPHandler(t, app)
	const workers = 12
	var calls sync.WaitGroup
	for id := range workers {
		calls.Go(func() {
			url := fmt.Sprintf("/measured/pair?aaa=ignored&second=B%d&first=A%d", id, id)
			req := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, url, nil))
			matched, _, err := router.Match(req)
			if err != nil || matched == nil || !matched.IsAuto() {
				t.Errorf("自动路由匹配失败，%v", err)
				return
			}
			resp := handler.dispatch(matched, req)
			if resp.GetStatus() != http.StatusOK || resp.GetContent() != fmt.Sprintf("A%d|B%d", id, id) {
				t.Errorf("请求 %d 收到 %d %q", id, resp.GetStatus(), resp.GetContent())
			}
		})
	}
	calls.Wait()
}
