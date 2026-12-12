package http

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/telemetry"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func recordingHTTPTracing(t *testing.T, app *framework.App) (*telemetry.Tracing, *tracetest.SpanRecorder) {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder), sdktrace.WithSampler(sdktrace.AlwaysSample()))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	tracing, err := telemetry.New(telemetry.Config{
		Enabled: true, Provider: provider, Propagator: propagation.TraceContext{}, InstrumentationName: "thinkgo.http.test",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Instance(string(framework.ServiceTelemetry), tracing); err != nil {
		t.Fatal(err)
	}
	return tracing, recorder
}

func recordedHTTPStatus(span sdktrace.ReadOnlySpan) int64 {
	for _, attr := range span.Attributes() {
		if attr.Key == "http.response.status_code" {
			return attr.Value.AsInt64()
		}
	}
	return 0
}

type failedTraceBoot struct{}

func (*failedTraceBoot) Register(*framework.App) error { return nil }
func (*failedTraceBoot) Boot(*framework.App) error     { return errors.New("启动失败") }

// 请求早退只能结束自己创建的 Span，继承的外层 Span 仍由其所有者在响应完成后结算。
func TestNestedHTTPRequestsEndOnlyOwnedSpans(t *testing.T) {
	for _, mode := range []string{"缺少URL", "启动失败", "正常子请求"} {
		t.Run(mode, func(t *testing.T) {
			app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": false})
			tracing, recorder := recordingHTTPTracing(t, app)
			if mode == "启动失败" {
				if err := app.RegisterProvider(&failedTraceBoot{}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := mustHTTPRoute(t, app).Get("/inner", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusCreated)
			})); err != nil {
				t.Fatal(err)
			}
			kernel := newTestHTTPHandler(t, app)
			outerCtx, outer := tracing.StartServer(t.Context(), nil, "OUTER", "", "")
			request := httptest.NewRequest(http.MethodGet, "/inner", nil).WithContext(outerCtx)
			if mode == "缺少URL" {
				request.URL = nil
			}
			result := httptest.NewRecorder()
			kernel.ServeHTTP(result, request)
			ended := recorder.Ended()
			if mode == "正常子请求" {
				if len(ended) != 1 || ended[0].Parent().SpanID() != outer.SpanContext().SpanID() ||
					recordedHTTPStatus(ended[0]) != http.StatusCreated || ended[0].SpanContext().SpanID() == outer.SpanContext().SpanID() {
					t.Fatalf("子请求应只结束自身并保留正确的父子关系: %v", ended)
				}
			} else if len(ended) != 0 || result.Code < http.StatusBadRequest {
				t.Fatalf("子请求早退提前结束外层 Span：status=%d, ended=%d", result.Code, len(ended))
			}
			telemetry.EndHTTPServer(outerCtx, http.StatusOK, nil)
			finished := recorder.Ended()
			last := finished[len(finished)-1]
			if len(finished) != len(ended)+1 || last.SpanContext().SpanID() != outer.SpanContext().SpanID() ||
				recordedHTTPStatus(last) != http.StatusOK || last.Status().Code == codes.Error {
				t.Fatalf("外层请求状态或结束次数错误: %v", finished)
			}
		})
	}
}
