package context

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"testing"
	"time"
)

type wireOmission struct {
	Label    string `json:"label"`
	receiver **wireOmission
	calls    int
}

func (v *wireOmission) IsZero() bool {
	*v.receiver = v
	v.calls++
	return v.Label == ""
}

// 业务的 IsZero 可以记录调用；字段选择和调用接收者都应与标准库一致。
func TestMarshalJSONUsesOriginalOmitZeroReceiver(t *testing.T) {
	type packet struct {
		*privateTimes
		Note wireOmission `json:"note,omitzero"`
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	for _, label := range []string{"", "已支付"} {
		var actualReceiver, nativeReceiver *wireOmission
		source := &packet{&privateTimes{at}, wireOmission{Label: label, receiver: &actualReceiver}}
		native := &packet{&privateTimes{at.UTC()}, wireOmission{Label: label, receiver: &nativeReceiver}}
		got, err := MarshalJSON(source)
		want, nativeErr := json.Marshal(native)
		if err != nil || nativeErr != nil || !bytes.Equal(got, want) {
			t.Fatalf("字段取舍不一致：%s，%s，%v，%v", got, want, err, nativeErr)
		}
		if actualReceiver != &source.Note || nativeReceiver != &native.Note || source.Note.calls != 1 || source.At != at {
			t.Fatal("IsZero 未在原字段上调用一次，或原始时间发生改变")
		}
	}
}

// 同刻的不同当地时间可作两个键；业务覆盖它自己的类型时，标准时间值仍输出 UTC。
func TestMarshalJSONComposesBusinessMarshalersAndRetainsTimeKeys(t *testing.T) {
	type label string
	type payment struct {
		At   time.Time `json:"at"`
		Name label     `json:"name"`
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	later := at.In(time.FixedZone("另一地", 2*60*60))
	input := map[time.Time]payment{at: {at, "一"}, later: {later, "二"}}
	native := map[time.Time]payment{at: {at.UTC(), "一"}, later: {later.UTC(), "二"}}
	names := jsonv2.MarshalFunc(func(v label) ([]byte, error) { return json.Marshal("订单" + string(v)) })
	times := jsonv2.MarshalFunc(func(time.Time) ([]byte, error) {
		t.Fatal("框架的标准时间规则被覆盖")
		return nil, nil
	})
	got, err := MarshalJSON(input, jsonv2.WithMarshalers(jsonv2.JoinMarshalers(times, names)))
	want, nativeErr := jsonv2.Marshal(native, json.DefaultOptionsV1(), jsonv2.WithMarshalers(names))
	if err != nil || nativeErr != nil || !bytes.Equal(got, want) {
		t.Fatalf("时间键、时间值或业务名称变化：%s，%s，%v，%v", got, want, err, nativeErr)
	}
}

// 带 string 标签的字符串会经历内外两层引用，每层均保留标准库对 HTML 字符的处理。
func TestMarshalJSONKeepsNativeQuotedStringEscaping(t *testing.T) {
	type packet struct {
		*privateTimes
		Detail string `json:"detail,string"`
		Raw    string `json:"raw"`
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	label := `<支付>&"确认"`
	input, native := packet{&privateTimes{at}, label, label}, packet{&privateTimes{at.UTC()}, label, label}
	for _, escape := range []bool{false, true} {
		option := jsontext.EscapeForHTML(escape)
		got, err := MarshalJSON(input, option)
		want, nativeErr := jsonv2.Marshal(native, json.DefaultOptionsV1(), option)
		if err != nil || nativeErr != nil || !bytes.Equal(got, want) || bytes.Contains(got, []byte("<支付>")) == escape {
			t.Fatalf("HTML 转义 %t，输出 %s，期望 %s，错误 %v，%v", escape, got, want, err, nativeErr)
		}
	}
}
