package http

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3"
	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

type LedgerController struct{ framework.Controller }

func (controller *LedgerController) Submit(request *fwcontext.Request) string {
	if controller.App == nil || controller.Request != request {
		return "missing context"
	}
	return "posted"
}

type regionalLedger struct{ LedgerController }
type layeredLedger struct{ regionalLedger }

type BackupLedger struct{ LedgerController }

type RecursiveLedger struct {
	*RecursiveLedger
	*LedgerController
	*BackupLedger
}

func (controller *RecursiveLedger) Submit(request *fwcontext.Request) string {
	if controller.RecursiveLedger == nil || controller.LedgerController == nil || controller.BackupLedger != nil {
		return "wrong field order"
	}
	return controller.LedgerController.Submit(request)
}

type privateLedger struct{ LedgerController }
type privateLedgerReceiver struct{ *privateLedger }

// 同一动作名的工厂可替换接收者类型。循环嵌入按原声明顺序选第一项，
// 私有空指针不可代为创建，已构造的私有指针仍可注入其公开字段。
func TestControllerDispatchUsesCurrentReceiverAndWritableFields(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]interface{}{"enable": false})
	var receiver any
	app.BindFactory("Ledger", func() interface{} { return receiver })
	handler := newTestHTTPHandler(t, app)
	matched := routeForDispatchTest(t, "Ledger@Submit")
	for _, test := range []struct {
		receiver any
		status   int
	}{
		{&RecursiveLedger{}, http.StatusOK},
		{&privateLedgerReceiver{}, http.StatusInternalServerError},
		{&privateLedgerReceiver{&privateLedger{}}, http.StatusOK},
		{&RecursiveLedger{}, http.StatusOK},
	} {
		receiver = test.receiver
		request := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/ledger", nil))
		response := handler.dispatch(matched, request)
		if response.GetStatus() != test.status || test.status == http.StatusOK && response.GetContent() != "posted" {
			t.Fatalf("接收者 %T 使用了错误的注入路径：status=%d content=%q", receiver, response.GetStatus(), response.GetContent())
		}
	}
}

// 两种路由调用相同业务动作；多级控制器名及嵌入结构只需在计划编译时解析。
func ledgerDispatch(t testing.TB, layered bool) func() {
	t.Helper()
	app := newTestHTTPApp(t, t.TempDir(), map[string]interface{}{"enable": false})
	name, target, controller, action := "Ledger", "Ledger@Submit", "Ledger", "Submit"
	factory := func() interface{} { return &LedgerController{} }
	if layered {
		name, target = "Billing.Regional.DailyLedger", "billing/regional/daily_ledger/submit"
		controller, action = "billing.regional.DailyLedger", "submit"
		factory = func() interface{} { return &layeredLedger{} }
	}
	app.BindFactory(name, factory)
	handler, err := NewHttp(app)
	if err != nil {
		t.Fatal(err)
	}
	matched, err := mustHTTPRoute(t, app).Get("/ledger", target)
	if err != nil {
		t.Fatal(err)
	}
	req := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/ledger", nil))
	return func() {
		response := handler.dispatch(matched, req)
		if response.GetStatus() != http.StatusOK || response.GetContent() != "posted" || req.Controller() != controller || req.Action() != action {
			t.Fatalf("控制器分发失败：status=%d content=%q controller=%q action=%q", response.GetStatus(), response.GetContent(), req.Controller(), req.Action())
		}
	}
}

func TestWarmControllerDispatchPreparationAllocations(t *testing.T) {
	const samples = 100
	plain := testing.AllocsPerRun(samples, ledgerDispatch(t, false))
	layered := testing.AllocsPerRun(samples, ledgerDispatch(t, true))
	if layered > plain {
		t.Fatalf("热分发重复为控制器名称或嵌入结构分配内存：普通=%.0f 分层=%.0f", plain, layered)
	}
}

func BenchmarkWarmControllerDispatch(b *testing.B) {
	for _, test := range []struct {
		name    string
		layered bool
	}{{"Plain", false}, {"Layered", true}} {
		b.Run(test.name, func(b *testing.B) {
			dispatch := ledgerDispatch(b, test.layered)
			dispatch()
			b.ReportAllocs()
			for b.Loop() {
				dispatch()
			}
		})
	}
}

// 工厂交替返回两种具体类型时，每次都需要重建反射计划。
func BenchmarkChangingControllerDispatch(b *testing.B) {
	app := newTestHTTPApp(b, b.TempDir(), map[string]interface{}{"enable": false})
	var alternate bool
	app.BindFactory("Ledger", func() interface{} {
		alternate = !alternate
		if alternate {
			return &LedgerController{}
		}
		return &layeredLedger{}
	})
	handler, err := NewHttp(app)
	if err != nil {
		b.Fatal(err)
	}
	matched, err := mustHTTPRoute(b, app).Get("/ledger", "Ledger@Submit")
	if err != nil {
		b.Fatal(err)
	}
	req := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/ledger", nil))
	b.ReportAllocs()
	for b.Loop() {
		if response := handler.dispatch(matched, req); response.GetStatus() != http.StatusOK || response.GetContent() != "posted" {
			b.Fatal("工厂替换控制器类型后未执行正确动作")
		}
	}
}
