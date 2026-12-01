package context

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

type privateTimes struct {
	At time.Time `json:"when"`
}

type privatePeriod struct {
	*privateTimes
	Note string `json:"note,omitempty"`
}

type privateMapKey struct {
	name  string
	calls *int
}

func (k privateMapKey) MarshalText() ([]byte, error) {
	*k.calls++
	return []byte(k.name), nil
}

type privateJSONLiteral struct {
	raw   string
	calls *int
}

func (v privateJSONLiteral) MarshalJSON() ([]byte, error) {
	*v.calls++
	return []byte(v.raw), nil
}

func TestJSONTimePrivatePointerUsesWireFields(t *testing.T) {
	at := time.Date(2026, time.July, 25, 0, 30, 0, 123456789, time.FixedZone("business", 8*60*60))
	in, utc := privatePeriod{&privateTimes{at}, "审批"}, privatePeriod{&privateTimes{at.UTC()}, "审批"}
	type nested struct{ *privatePeriod }
	type named struct {
		*privateTimes `json:"times,omitempty"`
		Label         string `json:"label,string"`
	}
	type shadowed struct {
		*privateTimes
		Label string `json:"when"`
	}
	type hidden struct {
		*privateTimes `json:"-"`
	}
	for _, tc := range []struct {
		name     string
		in, want any
	}{
		{"列表中的私有嵌入", []privatePeriod{in, {}}, []privatePeriod{utc, {}}},
		{"映射中的多层嵌入", map[string]any{"当前": nested{&in}}, map[string]any{"当前": nested{&utc}}},
		{"具名与引用选项", named{in.privateTimes, "x"}, named{utc.privateTimes, "x"}},
		{"外层遮蔽", shadowed{in.privateTimes, "在库"}, shadowed{in.privateTimes, "在库"}},
		{"跳过嵌入", hidden{in.privateTimes}, hidden{in.privateTimes}},
	} {
		t.Run(tc.name, func(t *testing.T) { assertJSONTimeResponses(t, tc.in, tc.want) })
	}
	if in.At != at {
		t.Fatal("写入 JSON 或 JSONP 修改了业务对象")
	}
}

// 相同的文本可来自映射键、自定义编码器、原始 JSON 和实际时间，只有时间值适用 UTC 协议。
func TestJSONTimePrivatePointerRespectsOpaqueEncoders(t *testing.T) {
	at := time.Date(2026, time.July, 25, 0, 30, 0, 0, time.FixedZone("business", 8*60*60))
	literal, _ := json.Marshal(at)
	wantTime, _ := json.Marshal(at.UTC())
	var keys, encoders int
	type packet struct {
		*privateTimes
		Literal json.RawMessage                      `json:"literal"`
		Labels  map[privateMapKey]privateJSONLiteral `json:"labels"`
	}
	input := &packet{&privateTimes{at}, literal, map[privateMapKey]privateJSONLiteral{
		{at.Format(time.RFC3339Nano), &keys}: {string(literal), &encoders},
	}}
	want := `{"when":` + string(wantTime) + `,"literal":` + string(literal) + `,"labels":{` + string(literal) + `:` + string(literal) + `}}`
	if got := string(NewResponse().Json(input).GetBody()); got != want || keys != 1 || encoders != 1 || input.At != at {
		t.Fatalf("响应=%s，期望=%s，键调用=%d，自定义值调用=%d，源时间=%s", got, want, keys, encoders, input.At)
	}
}

func TestJSONTimePrivatePointerCycleRetainsEncoderError(t *testing.T) {
	type cycle struct {
		*privateTimes
		Next *cycle
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	value := &cycle{privateTimes: &privateTimes{at}}
	value.Next = value
	_, err := json.Marshal(NormalizeJSONTimes(value))
	var unsupported *json.UnsupportedValueError
	if !errors.As(err, &unsupported) {
		t.Fatalf("循环应保留标准 JSON 错误类型: %v", err)
	}
}
