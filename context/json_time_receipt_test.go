package context_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	think "github.com/zhuhanxin0308/thinkgo/v3/context"
)

type reviewReceiptViews []bool

func (q reviewReceiptViews) IsZero() bool {
	if cap(q) == 0 {
		return true
	}
	slot := &q[:cap(q)][0]
	issued := *slot
	*slot = true
	return issued
}

// 预览与收据是同一登记位的两个视图。先展示预览，即应在同一响应中省略已登记的收据。
func TestReviewJSONOverlappingReceiptViews(t *testing.T) {
	type clock struct{ At time.Time }
	type document struct {
		*clock
		Preview reviewReceiptViews `json:"preview,omitzero"`
		Receipt reviewReceiptViews `json:"receipt,omitzero"`
	}
	makeDoc := func(at time.Time) document {
		slots := reviewReceiptViews{false}
		return document{&clock{at}, slots[:0], slots[:1]}
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	control, err := json.Marshal(makeDoc(at.UTC()))
	if err != nil {
		t.Fatal(err)
	}
	type output struct {
		Preview json.RawMessage
		Receipt json.RawMessage
	}
	var want output
	if err := json.Unmarshal(control, &want); err != nil || string(want.Preview) != "[]" || want.Receipt != nil {
		t.Fatalf("原生 UTC 对照：%s，错误=%v", control, err)
	}
	for _, endpoint := range []string{"Json", "Jsonp"} {
		t.Run(endpoint, func(t *testing.T) {
			var response *think.Response
			if endpoint == "Json" {
				response = think.NewResponse().Json(makeDoc(at))
			} else {
				response = think.NewResponse().Jsonp("onReceipt", makeDoc(at))
			}
			body := string(response.GetBody())
			payload := body
			if endpoint == "Jsonp" {
				var ok bool
				payload, ok = strings.CutPrefix(payload, "onReceipt(")
				if !ok || !strings.HasSuffix(payload, ");") {
					t.Fatalf("JSONP 包装无效：%s", body)
				}
				payload = strings.TrimSuffix(payload, ");")
			}
			var got output
			if err := json.Unmarshal([]byte(payload), &got); err != nil || response.Error() != nil ||
				string(got.Preview) != string(want.Preview) || string(got.Receipt) != string(want.Receipt) {
				t.Fatalf("原生 UTC 对照=%s，响应=%s，响应错误=%v，解码错误=%v", control, body, response.Error(), err)
			}
			t.Logf("原生 UTC 对照=%s，响应=%s", control, body)
		})
	}
}

// 收据先于预览时，两个视图的省略顺序和原始登记位的变化都应与原生编码一致。
func TestJSONTimePublicReceiptBeforePreview(t *testing.T) {
	type report struct {
		Updated time.Time          `json:"updated"`
		Receipt reviewReceiptViews `json:"receipt,omitzero"`
		Preview reviewReceiptViews `json:"preview,omitzero"`
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	type clock struct{ At time.Time }
	for _, private := range []bool{false, true} {
		makeDoc := func(v time.Time, slots reviewReceiptViews) any {
			r := report{v, slots[:1], slots[:0]}
			if private {
				return struct {
					*clock
					report
				}{&clock{v}, r}
			}
			return r
		}
		nativeSlots := reviewReceiptViews{false}
		want, err := json.Marshal(makeDoc(at.UTC(), nativeSlots))
		if err != nil {
			t.Fatal(err)
		}
		for _, jsonp := range []bool{false, true} {
			slots := reviewReceiptViews{false}
			input, response, expected := makeDoc(at, slots), think.NewResponse(), string(want)
			if jsonp {
				response.Jsonp("receive", input)
				expected = "receive(" + expected + ");"
			} else {
				response.Json(input)
			}
			if response.Error() != nil || string(response.GetBody()) != expected || slots[0] != nativeSlots[0] {
				t.Errorf("私有时钟=%t，响应 %s/%v，期望 %s，原登记位=%t", private, response.GetBody(), response.Error(), expected, slots[0])
			}
		}
	}
}

type issuedSchedule struct {
	At    time.Time `json:"at"`
	Calls int       `json:"calls"`
	self  *issuedSchedule
}

type printedReceiptNumber int

func (n printedReceiptNumber) IsZero() bool { return n == 0 }

// 具名编号即使参与省略判断，其 JSON 表示仍须遵循底层数值字段的 string 标签。
func TestJSONTimeReceiptNumberKeepsQuotedRepresentation(t *testing.T) {
	type dispatch struct {
		At     time.Time
		Number printedReceiptNumber `json:"number,string,omitzero"`
	}
	type report struct{ *dispatch }
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	want, err := json.Marshal(report{&dispatch{at.UTC(), 17}})
	got := think.NewResponse().Json(report{&dispatch{at, 17}})
	if err != nil || got.Error() != nil || string(got.GetBody()) != string(want) {
		t.Fatalf("响应 %s/%v，原生 %s/%v", got.GetBody(), got.Error(), want, err)
	}
}

type issuedReceiptNumber int

func (n *issuedReceiptNumber) IsZero() bool {
	*n++
	return false
}

// 两个响应连续使用同一序列。原生在字段位置登记，旧、新编码器按各自顺序判断组合省略标签。
func TestJSONTimeNativeReceiptNumberRegistration(t *testing.T) {
	type series struct {
		At     time.Time
		Number issuedReceiptNumber `json:"number,string,omitzero"`
	}
	type optionalSeries struct {
		At     time.Time
		Number issuedReceiptNumber `json:"number,string,omitempty,omitzero"`
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	for _, makeDoc := range []func(time.Time, issuedReceiptNumber) (any, *issuedReceiptNumber){
		func(at time.Time, v issuedReceiptNumber) (any, *issuedReceiptNumber) {
			s := &series{at, v}
			return struct{ *series }{s}, &s.Number
		},
		func(at time.Time, v issuedReceiptNumber) (any, *issuedReceiptNumber) {
			s := &optionalSeries{at, v}
			return struct{ *optionalSeries }{s}, &s.Number
		},
	} {
		for _, start := range []issuedReceiptNumber{-1, 0, 16} {
			input, number := makeDoc(at, start)
			native, nativeNumber := makeDoc(at.UTC(), start)
			for _, jsonp := range []bool{false, true} {
				want, err := json.Marshal(native)
				response := think.NewResponse()
				if jsonp {
					response.Jsonp("receive", input)
					want = []byte("receive(" + string(want) + ");")
				} else {
					response.Json(input)
				}
				if err != nil || response.Error() != nil || string(response.GetBody()) != string(want) || *number != *nativeNumber {
					t.Errorf("初值%d，响应 %s/%v，编号%d；原生 %s/%v，编号%d", start, response.GetBody(), response.Error(), *number, want, err, *nativeNumber)
				}
			}
		}
	}
}

// 公开编号可以按值随报表传入，也可以绑定到可寻址字段或独立指针，调用后状态须与原生相同。
func TestJSONTimeReceiptNumberKeepsFieldAddressability(t *testing.T) {
	type clock struct{ At time.Time }
	type report struct {
		*clock
		Number issuedReceiptNumber `json:"number,string,omitzero"`
	}
	type pointerReport struct {
		*clock
		Number *issuedReceiptNumber `json:"number,string,omitzero"`
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	for _, makeDoc := range []func(time.Time) (any, *issuedReceiptNumber){
		func(at time.Time) (any, *issuedReceiptNumber) {
			r := report{&clock{at}, 16}
			return r, &r.Number
		},
		func(at time.Time) (any, *issuedReceiptNumber) {
			r := &report{&clock{at}, 16}
			return r, &r.Number
		},
		func(at time.Time) (any, *issuedReceiptNumber) {
			n := issuedReceiptNumber(16)
			return pointerReport{&clock{at}, &n}, &n
		},
	} {
		input, number := makeDoc(at)
		native, nativeNumber := makeDoc(at.UTC())
		want, err := json.Marshal(native)
		got := think.NewResponse().Json(input)
		if err != nil || got.Error() != nil || string(got.GetBody()) != string(want) || *number != *nativeNumber {
			t.Errorf("%T 响应 %s/%v，编号%d；原生 %s/%v，编号%d", input, got.GetBody(), got.Error(), *number, want, err, *nativeNumber)
		}
	}
}

// 显式指针先登记同一序列，后面的按值字段须按轮到它时的编号判定是否为空。
func TestJSONTimeReceiptNumberReadsAfterPriorRegistration(t *testing.T) {
	type series struct {
		At     time.Time
		Issued *issuedReceiptNumber `json:"issued,string,omitzero"`
		Number issuedReceiptNumber  `json:"number,string,omitempty,omitzero"`
	}
	type optional struct {
		At     time.Time
		Issued *issuedReceiptNumber `json:"issued,string,omitzero"`
		Number issuedReceiptNumber  `json:"number,string,omitempty"`
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	for _, makeDoc := range []func(time.Time, issuedReceiptNumber) (any, *issuedReceiptNumber){
		func(at time.Time, n issuedReceiptNumber) (any, *issuedReceiptNumber) {
			s := &series{At: at, Number: n}
			s.Issued = &s.Number
			return struct{ *series }{s}, &s.Number
		},
		func(at time.Time, n issuedReceiptNumber) (any, *issuedReceiptNumber) {
			s := &optional{At: at, Number: n}
			s.Issued = &s.Number
			return struct{ *optional }{s}, &s.Number
		},
	} {
		for _, start := range []issuedReceiptNumber{-1, 0} {
			for _, jsonp := range []bool{false, true} {
				input, number := makeDoc(at, start)
				native, nativeNumber := makeDoc(at.UTC(), start)
				want, err := json.Marshal(native)
				got := think.NewResponse()
				if jsonp {
					got.Jsonp("receive", input)
					want = []byte("receive(" + string(want) + ");")
				} else {
					got.Json(input)
				}
				if err != nil || got.Error() != nil || string(got.GetBody()) != string(want) || *number != *nativeNumber {
					t.Errorf("初值%d，响应 %s/%v，编号%d；原生 %s/%v，编号%d", start, got.GetBody(), got.Error(), *number, want, err, *nativeNumber)
				}
			}
		}
	}
}

func (r *issuedSchedule) IsZero() bool {
	r.Calls++
	return r != r.self
}

// 带时间的收据在原件上决定是否省略。保留后才输出 UTC 和本次登记后的内容。
func TestJSONTimePrivateDatedReceiptUsesNativeOmission(t *testing.T) {
	type dispatch struct {
		Ticket *issuedSchedule `json:"ticket,omitzero"`
	}
	type report struct{ *dispatch }
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("签发当地", 8*60*60))
	makeDoc := func(at time.Time) report {
		r := &issuedSchedule{At: at}
		r.self = r
		return report{&dispatch{r}}
	}
	control := makeDoc(at.UTC())
	want, err := json.Marshal(control)
	if err != nil || control.Ticket.Calls != 1 || string(want) != `{"ticket":{"at":"2026-07-24T16:30:00Z","calls":1}}` {
		t.Fatalf("原生收据：%s/%v，次数 %d", want, err, control.Ticket.Calls)
	}
	for _, jsonp := range []bool{false, true} {
		input, response, expected := makeDoc(at), think.NewResponse(), string(want)
		if jsonp {
			response.Jsonp("receive", input)
			expected = "receive(" + expected + ");"
		} else {
			response.Json(input)
		}
		if response.Error() != nil || string(response.GetBody()) != expected || input.Ticket.Calls != 1 || input.Ticket.At != at {
			t.Errorf("响应 %s/%v，期望 %s，原始收据 %+v", response.GetBody(), response.Error(), expected, input.Ticket)
		}
	}
}
