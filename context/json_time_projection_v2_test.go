//go:build goexperiment.jsonv2

package context

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"
)

func TestJSONTimeProjectionRetainsRejectedShadowedFormats(t *testing.T) {
	type invalid struct {
		*privateTimes
		Price int `json:"'price,format:rate'"`
		Other int `json:"Price"`
	}
	type formatted struct {
		List []any `json:"list,format:emitempty"`
	}
	type shadow struct {
		*privateTimes
		formatted
		Latest string `json:"list"`
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	for _, mode := range []func(any) ([]byte, error){
		json.Marshal,
		func(v any) ([]byte, error) { return jsonv2.Marshal(v) },
		func(v any) ([]byte, error) { return jsonv2.Marshal(v, experimentalJSONTimeFormat{}) },
	} {
		for _, data := range []func(time.Time) any{
			func(at time.Time) any { return invalid{&privateTimes{at}, 7, 9} },
			func(at time.Time) any { return shadow{privateTimes: &privateTimes{at}, Latest: "最新"} },
		} {
			want, refErr := mode(data(at.UTC()))
			got, err := mode(NormalizeJSONTimes(data(at)))
			if (err == nil) != (refErr == nil) || err == nil && string(got) != string(want) {
				t.Errorf("%T 落选字段仍应服从原生标签校验：%s/%v，期望 %s/%v", data(at), got, err, want, refErr)
			}
		}
	}
}

type projectedStreamTicket struct {
	reviewReceipt
	calls int
}

type signedReceiptHandle struct {
	self  *signedReceiptHandle
	calls *int
}

type signingSequence int

func (s *signingSequence) MarshalJSONTo(e *jsontext.Encoder) error {
	*s++
	return jsonv2.MarshalEncode(e, int(*s))
}

// 可取址的具名数字也能实现流式签发，连续两次响应应该递增同一字段。
func TestJSONTimeRetainsBoundScalarStream(t *testing.T) {
	type order struct {
		*privateTimes
		Receipt signingSequence
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	input, native := &order{privateTimes: &privateTimes{at}}, &order{privateTimes: &privateTimes{at.UTC()}}
	for _, jsonp := range []bool{false, true} {
		want, err := json.Marshal(native)
		if err != nil {
			t.Fatal(err)
		}
		response := NewResponse()
		if jsonp {
			response.Jsonp("receive", input)
			want = []byte("receive(" + string(want) + ");")
		} else {
			response.Json(input)
		}
		if response.Error() != nil || string(response.GetBody()) != string(want) || input.Receipt != native.Receipt {
			t.Errorf("签发序号 %d，期望 %d；响应 %s/%v，期望 %s", input.Receipt, native.Receipt, response.GetBody(), response.Error(), want)
		}
	}
}

func (r *signedReceiptHandle) MarshalJSONTo(e *jsontext.Encoder) error {
	*r.calls++
	if r != r.self {
		return errors.New("签名接收者与绑定的句柄不符")
	}
	return e.WriteToken(jsontext.String("已签名"))
}

// 同级私有时间需要投影，但与时间无关的业务方法仍须收到绑定的句柄。
func TestJSONTimeRetainsUnrelatedStreamHandle(t *testing.T) {
	type dispatch struct {
		*privateTimes
		Signature *signedReceiptHandle `json:"signature"`
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	var calls int
	r := &signedReceiptHandle{calls: &calls}
	r.self = r
	assertJSONTimeResponses(t, &dispatch{&privateTimes{at}, r}, &dispatch{&privateTimes{at.UTC()}, r})
	if calls != 3 {
		t.Errorf("原生、JSON 和 JSONP 每次均应调用一次，实得 %d", calls)
	}
}

// 编码器也可能通过字段地址接管业务，一份普通结构快照会改变该地址。
func TestJSONTimeRetainsAddressableStreamHandle(t *testing.T) {
	type line struct{ Signature signedReceiptHandle }
	type manifest struct{ Parcels []line }
	type dispatch struct {
		*privateTimes
		*manifest
		Signature signedReceiptHandle
		Lines     []line
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	var calls int
	makeOrder := func(at time.Time) *dispatch {
		order := &dispatch{privateTimes: &privateTimes{at}, manifest: &manifest{make([]line, 1)}, Lines: make([]line, 1)}
		order.Signature = signedReceiptHandle{&order.Signature, &calls}
		order.Lines[0].Signature = signedReceiptHandle{&order.Lines[0].Signature, &calls}
		order.Parcels[0].Signature = signedReceiptHandle{&order.Parcels[0].Signature, &calls}
		return order
	}
	assertJSONTimeResponses(t, makeOrder(at), makeOrder(at.UTC()))
	if calls != 9 {
		t.Errorf("三个签名句柄每次都应编码，实得 %d 次", calls)
	}
}

func (v *projectedStreamTicket) MarshalJSONTo(e *jsontext.Encoder) error {
	v.calls++
	return e.WriteToken(jsontext.String(v.ID))
}

type projectedDualTicket struct {
	projectedStreamTicket
	self *projectedDualTicket
}

func (v *projectedDualTicket) MarshalJSONTo(e *jsontext.Encoder) error {
	if v != v.self {
		return errors.New("业务编码器收到另一个接收者")
	}
	return v.projectedStreamTicket.MarshalJSONTo(e)
}

func (v *projectedDualTicket) MarshalJSON() ([]byte, error) {
	v.calls++
	return json.Marshal(v.ID)
}

func TestJSONTimeOpaqueReceiversRemainSharedAcrossProjection(t *testing.T) {
	type zeroer interface{ IsZero() bool }
	type dispatch[T any] struct {
		At     time.Time
		Ticket T `json:"ticket,omitzero"`
	}
	type order[T any] struct {
		*dispatch[T]
		Receipt zeroer `json:"receipt,omitzero"`
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	for _, tc := range []struct {
		name string
		make func(time.Time) (any, *projectedStreamTicket)
	}{
		{"流式编码器", func(at time.Time) (any, *projectedStreamTicket) {
			v := &projectedStreamTicket{reviewReceipt: reviewReceipt{ID: "R"}}
			return order[*projectedStreamTicket]{&dispatch[*projectedStreamTicket]{at, v}, v}, v
		}},
		{"双编码器", func(at time.Time) (any, *projectedStreamTicket) {
			v := &projectedDualTicket{projectedStreamTicket: projectedStreamTicket{reviewReceipt: reviewReceipt{ID: "R"}}}
			v.self = v
			return order[*projectedDualTicket]{&dispatch[*projectedDualTicket]{at, v}, v}, &v.projectedStreamTicket
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			native, reference := tc.make(at.UTC())
			want, err := json.Marshal(native)
			if err != nil || string(want) != `{"At":"2026-07-24T16:30:00Z","ticket":"R"}` || !reference.quoted || reference.calls != 1 {
				t.Fatalf("原生输出 %s，原始收据 %+v，错误 %v", want, reference, err)
			}
			// 同一业务句柄既参与两处省略判断，也执行编码；其记账与原生调用一致。
			input, receipt := tc.make(at)
			response := NewResponse().Json(input)
			if response.Error() != nil || string(response.GetBody()) != string(want) || *receipt != *reference {
				t.Errorf("响应 %s/%v，原始收据 %+v；期望 %s，原始收据 %+v", response.GetBody(), response.Error(), receipt, want, reference)
			}
		})
	}
}

// Go 1.27 的实验格式扩展由调用者显式传给编码器。
type experimentalJSONTimeFormat struct{ jsonv2.Options }

func (experimentalJSONTimeFormat) ExperimentalSupportFormatTag() bool { return true }

type projectedReceiptIDs []any

func (projectedReceiptIDs) MarshalJSON() ([]byte, error) { return []byte(`"未开具"`), nil }

func TestJSONTimeProjectionUsesActiveOmissionMode(t *testing.T) {
	type invoice struct {
		*privateTimes
		Receipts projectedReceiptIDs `json:"receipts,omitempty"`
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	for _, mode := range []struct {
		name    string
		marshal func(any) ([]byte, error)
	}{
		{"按 Go 值省略", json.Marshal},
		{"按编码结果省略", func(v any) ([]byte, error) { return jsonv2.Marshal(v) }},
	} {
		t.Run(mode.name, func(t *testing.T) {
			want, err := mode.marshal(invoice{&privateTimes{at.UTC()}, projectedReceiptIDs{}})
			if err != nil {
				t.Fatal(err)
			}
			got, err := mode.marshal(NormalizeJSONTimes(invoice{&privateTimes{at}, projectedReceiptIDs{}}))
			if err != nil || string(got) != string(want) {
				t.Fatalf("响应 %s，期望 %s，错误 %v", got, want, err)
			}
		})
	}
}

func TestJSONTimeProjectionKeepsExplicitFormats(t *testing.T) {
	type report struct {
		*privateTimes
		List    []any          `json:"list,format:emitempty"`
		Labels  map[string]any `json:"labels,format:emitempty"`
		Blob    []byte         `json:"blob,format:hex"`
		Day     time.Time      `json:"day,format:DateOnly"`
		Elapsed time.Duration  `json:"elapsed,format:units"`
		Rate    float64        `json:"rate,format:nonfinite"`
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	payload := func(at time.Time) report {
		return report{privateTimes: &privateTimes{at}, Blob: []byte{31}, Day: at, Elapsed: time.Second, Rate: math.Inf(1)}
	}
	opts := experimentalJSONTimeFormat{}
	want, err := jsonv2.Marshal(payload(at.UTC()), opts)
	if err != nil {
		t.Fatal(err)
	}
	in := payload(at)
	got, err := jsonv2.Marshal(NormalizeJSONTimes(in), opts)
	if err != nil || string(got) != string(want) || in.At != at {
		t.Errorf("格式化响应 %s，期望 %s，错误 %v", got, want, err)
	}
}

type privateStreamPeriod struct {
	*privateTimes
	fallback bool
	called   func(string)
}

type privateShippingSchedule struct {
	Price *streamedSettlementDay `json:"price"`
}

type privateStreamWithZero struct{ streamedSettlementDay }

func (*privateStreamWithZero) IsZero() bool { return false }

func TestJSONTimePrivateOmissionPreservesStreamingInput(t *testing.T) {
	type schedule struct {
		Price *privateStreamWithZero `json:"price,omitzero"`
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	for _, fallback := range []bool{false, true} {
		var calls int
		price := &privateStreamWithZero{streamedSettlementDay{at, fallback, func() { calls++ }}}
		doc := struct{ *schedule }{&schedule{price}}
		want := `{"price":"2026-07-25"}`
		if fallback {
			want = `{"price":{"At":"2026-07-24T16:30:00Z"}}`
		}
		response := NewResponse().Json(doc)
		if response.Error() != nil || string(response.GetBody()) != want || calls != 1 || price.At != at {
			t.Errorf("回退=%t，响应 %s，调用 %d 次，错误 %v", fallback, response.GetBody(), calls, response.Error())
		}
	}
}

func TestJSONTimeProjectionKeepsOpaqueStreamingInputBehindPrivatePointer(t *testing.T) {
	type order struct{ *privateShippingSchedule }
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	for _, fallback := range []bool{false, true} {
		var calls int
		source := order{&privateShippingSchedule{&streamedSettlementDay{at, fallback, func() { calls++ }}}}
		want := `{"price":"2026-07-25"}`
		if fallback {
			want = `{"price":{"At":"2026-07-24T16:30:00Z"}}`
		}
		if got := string(NewResponse().Json(source).GetBody()); got != want || calls != 1 || source.Price.At != at {
			t.Errorf("回退=%t，输出=%s，期望=%s，调用=%d", fallback, got, want, calls)
		}
	}
}

func TestJSONTimeProjectionRetainsCompetingEmbeddedFallbacks(t *testing.T) {
	type Notes struct {
		Data jsontext.Value `json:",embed"`
	}
	type Periods struct {
		Data map[string]privatePeriod `json:",embed"`
	}
	type report struct {
		Notes
		Periods
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	input := report{Notes{jsontext.Value(`{"note":"ok"}`)}, Periods{map[string]privatePeriod{"at": {&privateTimes{at}, ""}}}}
	want, err := json.Marshal(input)
	if err != nil || string(want) != "{}" {
		t.Fatalf("原生同级后备字段 %s/%v", want, err)
	}
	if got := NormalizeJSONTimes(input); reflect.TypeOf(got) != reflect.TypeOf(input) {
		t.Fatalf("两个落选的展开字段使 %T 变为 %T", input, got)
	}
}

func (v *privateStreamPeriod) MarshalJSONTo(e *jsontext.Encoder) error {
	v.called(string(e.StackPointer()))
	if v.fallback {
		return errors.ErrUnsupported
	}
	// 业务显式选择了底层表示，此处的时间也必须遵循业务编码器自己的约定。
	return jsonv2.MarshalEncode(e, v.At)
}

func TestJSONTimeProjectionInvokesStreamingEncoderAtOriginalPosition(t *testing.T) {
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	type envelope struct{ Period *privateStreamPeriod }
	for _, fallback := range []bool{false, true} {
		var seen []string
		input := &envelope{&privateStreamPeriod{&privateTimes{at}, fallback, func(pos string) { seen = append(seen, pos) }}}
		want := `{"Period":"2026-07-25T00:30:00+08:00"}`
		if fallback {
			want = `{"Period":{"when":"2026-07-24T16:30:00Z"}}`
		}
		got := string(NewResponse().Json(input).GetBody())
		if got != want || len(seen) != 1 || seen[0] != "/Period" || input.Period.At != at {
			t.Errorf("回退=%t：%s，期望 %s；流式调用路径 %v", fallback, got, want, seen)
		}
	}
}
