package http

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3"
	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

type measuredQueryController struct{}

func (*measuredQueryController) Fixed(a, b, c, d, e, f, g, h string) string {
	return a + b + c + d + e + f + g + h
}

func (*measuredQueryController) Many(values ...string) string {
	// 计量范围内避开格式化器的共享对象池，竞态检测下池条目会被随机丢弃。
	return strconv.Itoa(len(values)) + "/" + values[0] + "/" + values[len(values)-1]
}

// 同一控制器、请求和响应处理，只改变调用方式。计时前完成路由注册和首次解析。
func measuredQueryDispatch(t testing.TB, direct, variadic, override bool, keyCount int) func() {
	t.Helper()
	fixed := framework.ControllerAction{ParameterNames: []string{"a", "b", "c", "d", "e", "f", "g", "h"}}
	many := framework.ControllerAction{ParameterNames: []string{"values"}}
	if direct {
		fixed.Invoke = func(controller any, args []reflect.Value) (any, error) {
			return controller.(*measuredQueryController).Fixed(
				args[0].Interface().(string), args[1].Interface().(string), args[2].Interface().(string), args[3].Interface().(string),
				args[4].Interface().(string), args[5].Interface().(string), args[6].Interface().(string), args[7].Interface().(string)), nil
		}
		many.Invoke = func(controller any, args []reflect.Value) (any, error) {
			return controller.(*measuredQueryController).Many(args[0].Interface().([]string)...), nil
		}
	}
	app := newActionHTTPApp(t, "Measured", &measuredQueryController{}, map[string]framework.ControllerAction{"Fixed": fixed, "Many": many})
	handler, err := NewHttp(app)
	if err != nil {
		t.Fatal(err)
	}
	target, want := "Measured@Fixed", "abcdefgh"
	query := url.Values{}
	if variadic {
		target = "Measured@Many"
		for index := range keyCount {
			query.Add("values", fmt.Sprint(index))
		}
		want = fmt.Sprintf("%d/0/%d", keyCount, keyCount-1)
	} else {
		for _, name := range fixed.ParameterNames {
			query.Set(name, name)
		}
	}
	for len(query) < keyCount {
		query.Set(fmt.Sprintf("0_unused_%d", len(query)), "ignored")
	}
	matched, err := mustHTTPRoute(t, app).Get("/query", target)
	if err != nil {
		t.Fatal(err)
	}
	req := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/query?"+query.Encode(), nil))
	if override {
		values := make(map[string]any, keyCount)
		for name, items := range query {
			values[name] = items
		}
		req.WithGet(values)
	}
	run := func() {
		resp := handler.dispatch(matched, req)
		if resp.GetStatus() != http.StatusOK || resp.GetContent() != want {
			t.Fatalf("查询绑定失败: status=%d want=%q got=%q", resp.GetStatus(), want, resp.GetContent())
		}
	}
	run()
	return run
}

func TestQueryArgumentAllocationsScaleWithValuesConsumed(t *testing.T) {
	const (
		narrow  = 8
		wide    = 64
		samples = 12
	)
	for _, override := range []bool{false, true} {
		for _, variadic := range []bool{false, true} {
			// 查询已解析，追加无关键和加长同名字符串切片均不应增加分配次数。
			small := testing.AllocsPerRun(samples, measuredQueryDispatch(t, true, variadic, override, narrow))
			large := testing.AllocsPerRun(samples, measuredQueryDispatch(t, true, variadic, override, wide))
			reflected := testing.AllocsPerRun(samples, measuredQueryDispatch(t, false, variadic, override, wide))
			if large > small || large >= reflected {
				t.Errorf("查询绑定分配增加: variadic=%t override=%t 8键=%.0f 64键=%.0f 64键反射=%.0f", variadic, override, small, large, reflected)
			}
		}
	}
}

func BenchmarkDispatchQueryArguments(b *testing.B) {
	const queryKeys = 64
	for _, direct := range []bool{false, true} {
		for _, variadic := range []bool{false, true} {
			for _, override := range []bool{false, true} {
				name := fmt.Sprintf("direct=%t/variadic=%t/override=%t", direct, variadic, override)
				b.Run(name, func(b *testing.B) {
					run := measuredQueryDispatch(b, direct, variadic, override, queryKeys)
					b.ReportAllocs()
					for b.Loop() {
						run()
					}
				})
			}
		}
	}
}
