package http

import (
	stdcontext "context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3"
	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/env"
	"github.com/zhuhanxin0308/thinkgo/v3/event"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/dotenvtest"
)

func TestServeHTTPOwnsCleanupLocallyWhileWritingBody(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": false})
	var handler *Http
	var written bool
	if _, err := mustHTTPRoute(t, app).Get("/", func() *fwcontext.Response {
		return fwcontext.NewResponse().Stream(func(w io.Writer) error {
			written = true
			if len(handler.endStates) != 0 || app.RequestTaskSnapshot().Active != 1 {
				t.Error("ServeHTTP should retain local ownership until cleanup, not enter the manual map")
			}
			_, err := io.WriteString(w, "ok")
			return err
		})
	}); err != nil {
		t.Fatal(err)
	}
	handler = newTestHTTPHandler(t, app)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if state := app.RequestTaskSnapshot(); !written || state.Active != 0 || state.Completed != 1 || rec.Body.String() != "ok" {
		t.Fatalf("unsettled serve: %#v body=%q", state, rec.Body.String())
	}
}

func TestManualRunsOwnDistinctCompletionWhenResponsesShareTemplate(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": false})
	template := fwcontext.NewResponse().Content("shared template")
	if _, err := mustHTTPRoute(t, app).Get("/", func() *fwcontext.Response { copy := *template; return &copy }); err != nil {
		t.Fatal(err)
	}
	handler := newTestHTTPHandler(t, app)
	first, second := handler.Run(), handler.Run()
	if first.Identity() == second.Identity() {
		t.Error("two admitted requests share their completion")
	}
	copied := *second
	handler.End(&copied)
	if state := app.RequestTaskSnapshot(); state.Active != 1 || state.Completed != 1 {
		t.Error(state)
	}
	handler.End(first)
	if state := app.RequestTaskSnapshot(); state.Active != 0 || state.Completed != 2 {
		t.Error(state)
	}
}

func TestRejectedManualRunsDoNotCreateRequestsOrEnterCompletionMap(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": false})
	requests := 0
	if err := app.BindFactory(string(framework.ServiceRequest), func(raw *http.Request, options ...fwcontext.RequestOption) (*fwcontext.Request, error) {
		requests++
		return fwcontext.NewRequest(raw, options...)
	}); err != nil {
		t.Fatal(err)
	}
	handler := newTestHTTPHandler(t, app)
	if err := handler.ensureInitialized(); err != nil {
		t.Fatal(err)
	}
	handler.srvConf.MaxOutstandingRequests = 1
	first := handler.Run()
	defer handler.End(first)
	for range 3 {
		if rejected := handler.Run(); rejected.GetStatus() != http.StatusServiceUnavailable {
			t.Fatalf("expected rejection, got %v", rejected.GetStatus())
		}
	}
	if requests != 1 || len(handler.endStates) != 1 || app.RequestTaskSnapshot().Active != 1 {
		t.Fatalf("unadmitted request retained: created=%d states=%d", requests, len(handler.endStates))
	}
}

func TestRejectedNativeManualRunsDoNotEnterEitherCompletionMap(t *testing.T) {
	base := t.TempDir()
	writeNativeHTTPConfig(t, base, `{"app_env":"test","default_app":"index","server":{"host":"127.0.0.1","port":8080},"compression":{"enable":false}}`)
	app := framework.NewConsoleAppUninitialized(base)
	t.Cleanup(func() { _ = app.Close() })
	if err := app.RegisterApplications(nativeHTTPGlobalLoader, framework.ApplicationDefinition{Name: "index", Register: nativeHTTPApplicationLoader("index")}); err != nil {
		t.Fatal(err)
	}
	handler, err := NewHttp(app)
	if err != nil {
		t.Fatal(err)
	}
	if err := handler.ensureInitialized(); err != nil {
		t.Fatal(err)
	}
	host := handler.applicationHost
	child := host.applications["index"]
	child.srvConf.MaxOutstandingRequests = 1
	first := handler.Run()
	defer handler.End(first)
	for range 3 {
		if rejected := handler.Run(); rejected.GetStatus() != http.StatusServiceUnavailable {
			t.Fatalf("expected rejection, got %v", rejected.GetStatus())
		}
	}
	if len(handler.endStates) != 0 || len(host.endHandlers) != 1 || len(child.endStates) != 1 || child.app.RequestTaskSnapshot().Active != 1 {
		t.Fatalf("unadmitted native request retained: parent=%d links=%d child=%d", len(handler.endStates), len(host.endHandlers), len(child.endStates))
	}
}

func TestNativeManualAdmissionPreservesSelectedEnvAndRejectedEndOrigin(t *testing.T) {
	base := t.TempDir()
	writeNativeHTTPConfig(t, base, `{"app_env":"test","default_app":"index","server":{"host":"127.0.0.1","port":8080},"compression":{"enable":false}}`)
	app := framework.NewConsoleAppUninitialized(base)
	t.Cleanup(func() { _ = app.Close() })
	if err := app.RegisterApplications(func(*framework.App) error { return nil }, framework.ApplicationDefinition{Name: "admin", Register: func(current *framework.App) error {
		return current.RegisterRouteLoader(func(routeApp *framework.App) error {
			routeApp.Route().Get("/", func(r *fwcontext.Request) string { return fmt.Sprint(r.Env("runtime_origin")) })
			return nil
		})
	}}, framework.ApplicationDefinition{Name: "index", Register: nativeHTTPApplicationLoader("index")}); err != nil {
		t.Fatal(err)
	}
	handler, err := NewHttp(app)
	if err != nil {
		t.Fatal(err)
	}
	if err := handler.ensureInitialized(); err != nil {
		t.Fatal(err)
	}
	host := handler.applicationHost
	child := host.applications["admin"]
	child.srvConf.MaxOutstandingRequests = 1
	for name, owner := range map[string]*framework.App{"root": app, "child": child.app} {
		file := filepath.Join(base, "fixture-"+name+".env")
		if err := dotenvtest.WriteFile(file, []byte("RUNTIME_ORIGIN="+name+"\n")); err != nil {
			t.Fatal(err)
		}
		environment := env.NewEnv()
		if err := environment.Load(file); err != nil {
			t.Fatal(err)
		}
		if err := owner.Instance(string(framework.ServiceEnv), environment); err != nil {
			t.Fatal(err)
		}
	}
	if app.Env().Get("runtime_origin") != "root" || child.app.Env().Get("runtime_origin") != "child" {
		t.Fatalf("test environments not isolated: same app=%t root=%q child=%q", app == child.app, app.Env().Get("runtime_origin"), child.app.Env().Get("runtime_origin"))
	}
	var rootEnded, childEnded int
	for owner, count := range map[*framework.App]*int{app: &rootEnded, child.app: &childEnded} {
		if err := owner.Event().Listen(event.EventHttpEnd, &event.SimpleListener{Handler: func(e event.Event) error {
			if e.(*event.HttpEndEvent).StatusCode == http.StatusServiceUnavailable {
				*count++
			}
			return nil
		}}); err != nil {
			t.Fatal(err)
		}
	}
	makeReq := func() *fwcontext.Request {
		return fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/admin", nil)).WithEnv(app.Env())
	}
	first := handler.Run(makeReq())
	defer handler.End(first)
	if first.GetContent() != "child" {
		t.Fatalf("wanted child env, got %q", first.GetContent())
	}
	rejected := handler.Run(makeReq())
	copied := *rejected
	handler.End(&copied)
	if rejected.GetStatus() != http.StatusServiceUnavailable || rootEnded != 0 || childEnded != 1 || len(host.endHandlers) != 1 || len(child.endStates) != 1 {
		t.Fatalf("wrong rejection cleanup origin: status=%d root=%d child=%d, host entries=%d child entries=%d", rejected.GetStatus(), rootEnded, childEnded, len(host.endHandlers), len(child.endStates))
	}
}

type factoryContextKey struct{}
type factoryContextListener struct{ value any }

func (l *factoryContextListener) Handle(event.Event) error {
	return fmt.Errorf("event ignored request context")
}
func (l *factoryContextListener) HandleContext(ctx stdcontext.Context, _ event.Event) error {
	l.value = ctx.Value(factoryContextKey{})
	return nil
}

func TestDefaultManualRunDispatchesHttpRunWithRequestFactoryContext(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": false})
	if err := app.BindFactory(string(framework.ServiceRequest), func(raw *http.Request, options ...fwcontext.RequestOption) (*fwcontext.Request, error) {
		return fwcontext.NewRequest(raw.WithContext(stdcontext.WithValue(raw.Context(), factoryContextKey{}, "from factory")), options...)
	}); err != nil {
		t.Fatal(err)
	}
	final := &factoryContextListener{}
	if err := app.Event().Listen(event.EventHttpRun, final); err != nil {
		t.Fatal(err)
	}
	handler := newTestHTTPHandler(t, app)
	response := handler.Run()
	defer handler.End(response)
	if final.value != "from factory" {
		t.Fatalf("listener lost factory context: %v", final.value)
	}
}
