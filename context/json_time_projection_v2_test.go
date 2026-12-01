//go:build goexperiment.jsonv2

package context

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"reflect"
	"testing"
	"time"
)

type privateStreamPeriod struct {
	*privateTimes
	fallback bool
	called   func(string)
}

type privateShippingSchedule struct {
	Price *streamedSettlementDay `json:"price"`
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
