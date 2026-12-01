package http

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/route"
)

type measuredQueryController struct{}

func (*measuredQueryController) Fixed(a, b, c, d, e, f, g, h string) string {
	return a + h
}

func (*measuredQueryController) Many(values ...string) string {
	return values[len(values)-1]
}

// 经过真实调度、反射调用及响应转换；只在设置阶段建立路由、请求与查询解析缓存。
func measuredQueryDispatch(t testing.TB, controller, variadic, override bool, keyCount int) func() {
	t.Helper()
	app := newTestHTTPApp(t, t.TempDir(), map[string]interface{}{"enable": false})
	if err := app.BindFactory("Measured", func() interface{} { return &measuredQueryController{} }); err != nil {
		t.Fatal(err)
	}
	handler, err := NewHttp(app)
	if err != nil {
		t.Fatal(err)
	}
	target := route.HandlerFunc((&measuredQueryController{}).Fixed)
	want := "q00q07"
	if variadic {
		target = (&measuredQueryController{}).Many
		want = fmt.Sprintf("q%02d", keyCount-1)
	}
	if controller {
		target = "Measured@Fixed"
		if variadic {
			target = "Measured@Many"
		}
	}
	matched, err := mustHTTPRoute(t, app).Get("/query", target)
	if err != nil {
		t.Fatal(err)
	}
	query := url.Values{}
	values := make(map[string]any, keyCount)
	for index := range keyCount {
		name := fmt.Sprintf("q%02d", index)
		query.Set(name, name)
		values[name] = name
	}
	req := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/query?"+query.Encode(), nil))
	if override {
		last := fmt.Sprintf("q%02d", keyCount-1)
		values[last] = []int{keyCount - 1}
		if variadic {
			want = fmt.Sprint(keyCount - 1)
		} else if keyCount == 8 {
			want = "q007"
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
	for _, controller := range []bool{false, true} {
		for _, override := range []bool{false, true} {
			small := testing.AllocsPerRun(samples, measuredQueryDispatch(t, controller, false, override, narrow))
			large := testing.AllocsPerRun(samples, measuredQueryDispatch(t, controller, false, override, wide))
			// 固定八个参数，多出的查询名只需一次枚举和排序，保留每个新增键一次分配的余量。
			if large-small > wide-narrow {
				t.Errorf("未选键导致逐参数复制: controller=%t override=%t 8键=%.0f 64键=%.0f", controller, override, small, large)
			}
			half := testing.AllocsPerRun(samples, measuredQueryDispatch(t, controller, true, override, wide/2))
			all := testing.AllocsPerRun(samples, measuredQueryDispatch(t, controller, true, override, wide))
			// 可变参数同时加倍名称数与消费数，正常线性工作仍远低于平方增长。
			if all > 3*half {
				t.Errorf("可变参数分配接近平方增长: controller=%t override=%t 32键=%.0f 64键=%.0f", controller, override, half, all)
			}
		}
	}
}

func BenchmarkDispatchQueryArguments(b *testing.B) {
	for _, controller := range []bool{false, true} {
		for _, variadic := range []bool{false, true} {
			for _, override := range []bool{false, true} {
				name := fmt.Sprintf("controller=%t/variadic=%t/override=%t", controller, variadic, override)
				b.Run(name, func(b *testing.B) {
					run := measuredQueryDispatch(b, controller, variadic, override, 64)
					b.ReportAllocs()
					for b.Loop() {
						run()
					}
				})
			}
		}
	}
}
