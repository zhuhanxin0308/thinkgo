package context

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"
)

type privateZeroPeriod struct {
	privatePeriod
	drop   bool
	called func(string)
}

func (v privateZeroPeriod) IsZero() bool {
	v.called("zero")
	return v.drop
}

type privateOrderedField struct {
	check func() error
}

type signedJSONField struct{ self *signedJSONField }

func (r *signedJSONField) MarshalJSON() ([]byte, error) {
	if r != r.self {
		return nil, errors.New("签名接收者与绑定的字段不符")
	}
	return []byte(`"已签名"`), nil
}

type signedTextField struct{ self *signedTextField }

func (r *signedTextField) MarshalText() ([]byte, error) {
	if r != r.self {
		return nil, errors.New("签名接收者与绑定的字段不符")
	}
	return []byte("已盖章"), nil
}

// JSON 和文本的指针方法也可能绑定到一个按值存储的字段。
func TestJSONTimeRetainsBoundJSONAndTextFields(t *testing.T) {
	type order struct {
		*privateTimes
		Signature signedJSONField
		Stamp     signedTextField
	}
	makeOrder := func(at time.Time) *order {
		in := &order{privateTimes: &privateTimes{at}}
		in.Signature.self = &in.Signature
		in.Stamp.self = &in.Stamp
		return in
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	assertJSONTimeResponses(t, makeOrder(at), makeOrder(at.UTC()))
}

func (v privateOrderedField) MarshalJSON() ([]byte, error) {
	return []byte("true"), v.check()
}

func TestJSONTimeProjectionOmissionAndEncoderOrder(t *testing.T) {
	tm := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	rejected := errors.New("订单审核失败")
	type order struct {
		*privateTimes
		First   privateOrderedField  `json:"first"`
		Review  privateZeroPeriod    `json:"review,omitzero"`
		Draft   []*privateZeroPeriod `json:"draft,omitempty"`
		Empty   []*privateZeroPeriod `json:"name-omitempty"`
		Nothing []*privateZeroPeriod `json:"nothing,omitzero"`
	}
	for _, fail := range []bool{false, true} {
		for _, omit := range []bool{true, false} {
			var calls []string
			call := func(name string) { calls = append(calls, name) }
			first := privateOrderedField{func() error {
				call("first")
				if fail {
					return rejected
				}
				return nil
			}}
			makeOrder := func(at time.Time) *order {
				return &order{&privateTimes{at}, first, privateZeroPeriod{privatePeriod{&privateTimes{at}, ""}, omit, call},
					[]*privateZeroPeriod{}, []*privateZeroPeriod{}, []*privateZeroPeriod{}}
			}
			want, wantErr := json.Marshal(makeOrder(tm.UTC()))
			wantCalls := append([]string(nil), calls...)
			calls = nil
			input := makeOrder(tm)
			got, err := json.Marshal(NormalizeJSONTimes(input))
			if string(got) != string(want) || errors.Is(err, rejected) != errors.Is(wantErr, rejected) ||
				!reflect.DeepEqual(calls, wantCalls) || input.At != tm {
				t.Errorf("省略=%t，失败=%t：%s/%v，期望 %s/%v；业务调用 %v，期望 %v", omit, fail, got, err, want, wantErr, calls, wantCalls)
			}
		}
	}
}

func TestJSONTimeProjectionRetainsFieldIdentityAndDominance(t *testing.T) {
	tm := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	type shadow struct {
		*privateTimes
		Identity   string
		JSONField0 string
	}
	type Left struct{ *privateTimes }
	type Right struct{ *privateTimes }
	type Book struct {
		Left
		Right
		Extra privatePeriod
	}
	type sameStructure struct {
		*privateTimes
		Other privatePeriod
	}
	assertJSONTimeResponses(t, &shadow{&privateTimes{tm}, "执照", "原件"}, &shadow{&privateTimes{tm.UTC()}, "执照", "原件"})
	makeBook := func(at time.Time) any {
		period := privatePeriod{&privateTimes{at}, ""}
		return Book{Left{period.privateTimes}, Right{period.privateTimes}, period}
	}
	assertJSONTimeResponses(t, makeBook(tm), makeBook(tm.UTC()))
	assertJSONTimeResponses(t, sameStructure{nil, privatePeriod{&privateTimes{tm}, ""}},
		sameStructure{nil, privatePeriod{&privateTimes{tm.UTC()}, ""}})
}

func TestJSONTimeProjectionLeavesAlreadyRepresentableValuesAlone(t *testing.T) {
	type business struct {
		*privateTimes
		Status string `json:"when"`
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	for _, v := range []any{business{&privateTimes{at}, "完成"}, privatePeriod{&privateTimes{at.UTC()}, ""}} {
		if got := NormalizeJSONTimes(v); reflect.TypeOf(got) != reflect.TypeOf(v) {
			t.Errorf("原本正确的 %T 变为 %T", v, got)
		}
	}
}

type privateOrders []struct {
	Period *privatePeriod
	called func()
}

type privateReadOnlyFields struct {
	Code string `json:"code"`
}

func (*privateReadOnlyFields) UnmarshalJSON([]byte) error { return nil }

func TestJSONTimeProjectionRetainsNativeNamedPrivateFieldVisibility(t *testing.T) {
	type pair struct {
		*privateTimes
		*privateReadOnlyFields `json:"readonly"`
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	field := &privateReadOnlyFields{"A"}
	assertJSONTimeResponses(t, &pair{&privateTimes{at}, field}, &pair{&privateTimes{at.UTC()}, field})
}

func TestJSONTimeProjectionKeepsExistingPublicFieldSnapshot(t *testing.T) {
	type receipt struct {
		*privateTimes
		Sent time.Time
		Data []byte
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	input := &receipt{&privateTimes{at}, at, []byte("A")}
	normalized := NormalizeJSONTimes(input)
	input.Sent = at.Add(time.Hour)
	input.Data[0] = 'B'
	want, err := json.Marshal(&receipt{&privateTimes{at.UTC()}, at.UTC(), []byte("A")})
	got, gotErr := json.Marshal(normalized)
	if err != nil || gotErr != nil || string(got) != string(want) || input.At != at {
		t.Fatalf("收据快照 %s/%v，期望 %s/%v", got, gotErr, want, err)
	}
}

func (p privateOrders) IsZero() bool {
	p[:cap(p)][0].called()
	return len(p) == 0
}

func TestJSONTimeProjectionUsesNativeCombinedOmissionOrder(t *testing.T) {
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	type message struct {
		*privateTimes
		Orders privateOrders `json:"orders,omitempty,omitzero"`
	}
	var checks int
	orders := make(privateOrders, 1)
	orders[0].called = func() { checks++ }
	_, err := json.Marshal(message{&privateTimes{at.UTC()}, orders[:0]})
	if err != nil {
		t.Fatal(err)
	}
	wantCalls := checks
	checks = 0
	if got := string(NewResponse().Json(message{&privateTimes{at}, orders[:0]}).GetBody()); got != `{"when":"2026-07-24T16:30:00Z"}` || checks != wantCalls {
		t.Errorf("空订单列表 %s，IsZero 调用 %d 次，原生调用 %d 次", got, checks, wantCalls)
	}
}
