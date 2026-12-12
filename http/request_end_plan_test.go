package http

import (
	stdcontext "context"
	stdhttp "net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/event"
)

// 小响应在压缩器 Close 时才提交，通道精确停在收尾监督判断与事件消费之间。
type endPlanCommitBarrier struct {
	*httptest.ResponseRecorder
	entered chan struct{}
	release chan struct{}
}

func (writer *endPlanCommitBarrier) WriteHeader(status int) {
	close(writer.entered)
	<-writer.release
	writer.ResponseRecorder.WriteHeader(status)
}

type endPlanContextListener struct {
	entered chan stdcontext.Context
	release chan struct{}
}

func (*endPlanContextListener) Handle(event.Event) error { return nil }

func (listener *endPlanContextListener) HandleContext(ctx stdcontext.Context, _ event.Event) error {
	listener.entered <- ctx
	<-listener.release
	return nil
}

// 本次计划之后新增的监听器只能在下一次收尾生效，不能落入没有截止时间的同步路径。
func TestServeHTTPCapturesDynamicEndListeners(t *testing.T) {
	for _, eventName := range []string{event.EventHttpEnd, "framework.*End"} {
		t.Run(eventName, func(t *testing.T) {
			app := newTestHTTPApp(t, t.TempDir(), map[string]interface{}{"enable": true})
			if err := mustHTTPConfig(t, app).Set("app.server.request_end_timeout_ms", int(requestEndBoundaryTestTimeout.Milliseconds())); err != nil {
				t.Fatal(err)
			}
			registry := mustHTTPMetrics(t, app)
			registry.Enable()
			_, spans := recordingHTTPTracing(t, app)
			closer := &signalingRequestScopedCloser{closed: make(chan struct{})}
			if err := app.BindScoped("end_plan.resource", func() interface{} { return closer }); err != nil {
				t.Fatal(err)
			}
			var requests atomic.Int32
			if _, err := mustHTTPRoute(t, app).Get("/end-plan", func(request *fwcontext.Request) *fwcontext.Response {
				if requests.Add(1) > 1 {
					if _, err := request.Make("end_plan.resource"); err != nil {
						t.Error(err)
					}
				}
				return fwcontext.NewResponse().Content("ready")
			}); err != nil {
				t.Fatal(err)
			}
			kernel := newTestHTTPHandler(t, app)
			writer := &endPlanCommitBarrier{
				ResponseRecorder: httptest.NewRecorder(), entered: make(chan struct{}), release: make(chan struct{}),
			}
			listener := &endPlanContextListener{entered: make(chan stdcontext.Context, 1), release: make(chan struct{})}
			var commitOnce, listenerOnce sync.Once
			releaseCommit := func() { commitOnce.Do(func() { close(writer.release) }) }
			releaseListener := func() { listenerOnce.Do(func() { close(listener.release) }) }
			t.Cleanup(releaseListener)
			t.Cleanup(releaseCommit)
			serve := func(target stdhttp.ResponseWriter) <-chan struct{} {
				done := make(chan struct{})
				go func() {
					defer close(done)
					raw := httptest.NewRequest(stdhttp.MethodGet, "/end-plan", nil)
					raw.Header.Set("Accept-Encoding", "gzip")
					kernel.ServeHTTP(target, raw)
				}()
				return done
			}
			firstDone := serve(writer)
			waitHTTPBoundarySignal(t, writer.entered, "压缩响应未到达计划捕获后的提交边界")
			if err := app.Event().Listen(eventName, listener); err != nil {
				t.Fatal(err)
			}
			following := make(chan struct{}, 1)
			if err := app.Event().Listen(event.EventHttpEnd, &event.SimpleListener{Handler: func(event.Event) error {
				following <- struct{}{}
				return nil
			}}); err != nil {
				t.Fatal(err)
			}
			releaseCommit()
			select {
			case <-firstDone:
			case ctx := <-listener.entered:
				releaseListener()
				waitHTTPBoundarySignal(t, firstDone, "释放错误准入的监听器后请求仍未结束")
				_, deadline := ctx.Deadline()
				t.Fatalf("计划捕获后的监听器进入当前请求，截止时间存在=%t", deadline)
			case <-time.After(requestEndBoundaryTestWait):
				t.Fatal("没有已准入监听器的请求未及时结束")
			}
			if snapshot := registry.Snapshot(); snapshot.Requests != 1 || snapshot.InFlight != 0 || len(spans.Ended()) != 1 {
				t.Fatalf("轻量请求未完成观测：%+v", snapshot)
			}

			secondDone := serve(httptest.NewRecorder())
			var endContext stdcontext.Context
			select {
			case endContext = <-listener.entered:
			case <-time.After(requestEndBoundaryTestWait):
				t.Fatal("新增监听器未在下一次请求生效")
			}
			if _, deadline := endContext.Deadline(); !deadline {
				t.Fatal("本次准入的监听器没有共享收尾截止时间")
			}
			waitHTTPBoundarySignal(t, secondDone, "阻塞监听器使 ServeHTTP 越过收尾预算")
			if endContext.Err() != stdcontext.DeadlineExceeded {
				t.Fatalf("收尾应由同一截止时间结束等待：%v", endContext.Err())
			}
			if snapshot := registry.Snapshot(); snapshot.Requests != 2 || snapshot.InFlight != 0 || len(spans.Ended()) != 2 {
				t.Fatalf("监督请求未完成观测：%+v", snapshot)
			}
			if app.RequestTaskSnapshot().Active != 1 {
				t.Fatal("监听器真实返回前提前归还请求租约")
			}
			for name, signal := range map[string]<-chan struct{}{"后续事件": following, "资源归还": closer.closed} {
				select {
				case <-signal:
					t.Fatalf("监听器尚未返回就开始%s", name)
				default:
				}
			}
			releaseListener()
			waitHTTPBoundarySignal(t, following, "监听器返回后未继续后续事件")
			waitHTTPBoundarySignal(t, closer.closed, "监听器返回后未归还资源")
			waitContext, cancel := stdcontext.WithTimeout(t.Context(), requestEndBoundaryTestWait)
			defer cancel()
			if err := app.WaitRequestTasks(waitContext); err != nil || app.RequestTaskSnapshot().Active != 0 {
				t.Fatalf("真实收尾未归还全部租约：%v", err)
			}
		})
	}
}
