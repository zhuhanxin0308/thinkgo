package context

import (
	"encoding/json"
	"testing"
	"time"
)

type settlementDay struct {
	At time.Time `json:"at"`
}

func (v *settlementDay) MarshalJSON() ([]byte, error) {
	return json.Marshal(v.At.Format(time.DateOnly))
}

type textSettlementDay settlementDay

func (v *textSettlementDay) MarshalText() ([]byte, error) {
	return []byte(v.At.Format(time.DateOnly)), nil
}

type appendedSettlementDay settlementDay

func (v *appendedSettlementDay) AppendText(dst []byte) ([]byte, error) {
	return append(dst, v.At.Format(time.DateOnly)...), nil
}

type valueSettlementDay settlementDay

func (v valueSettlementDay) MarshalJSON() ([]byte, error) {
	return json.Marshal(v.At.Format(time.DateOnly))
}

// TestJSONTimeHonorsAddressableEncoders 使用标准库确定实际采用的编码器，普通时间仍须输出 UTC。
func TestJSONTimeHonorsAddressableEncoders(t *testing.T) {
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("local", 8*60*60))
	local, utc := settlementDay{at}, settlementDay{at.UTC()}
	type payload struct {
		Day settlementDay `json:"day"`
		At  time.Time     `json:"at"`
	}
	for _, tc := range []struct {
		name string
		in   any
		want any
	}{
		{"直接指针", &local, &local}, {"按值的根", local, utc},
		{"切片元素", []settlementDay{local}, []settlementDay{local}},
		{"切片指针", []*settlementDay{nil, &local}, []*settlementDay{nil, &local}},
		{"接口中的值", []any{local}, []any{utc}},
		{"映射元素", map[string]settlementDay{"day": local}, map[string]settlementDay{"day": utc}},
		{"数组元素", [1]settlementDay{local}, [1]settlementDay{utc}},
		{"数组指针", &[1]settlementDay{local}, &[1]settlementDay{local}},
		{"结构体字段", payload{local, at}, payload{utc, at.UTC()}},
		{"结构体指针", &payload{local, at}, &payload{local, at.UTC()}},
		{"文本编码器", []textSettlementDay{{at}}, []textSettlementDay{{at}}},
		{"按值的编码器", valueSettlementDay{at}, valueSettlementDay{at}},
		{"接口中的标准时间", []json.Marshaler{at}, []json.Marshaler{at.UTC()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertJSONTimeResponses(t, tc.in, tc.want)
		})
	}
	// 旧版标准库只采用 MarshalText，采用新版实现时 AppendText 同样可以接管编码。
	appended := []appendedSettlementDay{{at}}
	encoded, err := json.Marshal(appended)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) == `["2026-07-25"]` {
		assertJSONTimeResponses(t, appended, appended)
	} else {
		assertJSONTimeResponses(t, appended, []appendedSettlementDay{{at.UTC()}})
	}
	if local.At != at {
		t.Fatal("规范化修改了调用方的日期")
	}
}

func assertJSONTimeResponses(t *testing.T, input, expected any) {
	t.Helper()
	want, err := json.Marshal(expected)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(NewResponse().Json(input).GetBody()); got != string(want) {
		t.Errorf("JSON 得到 %s，期望 %s", got, want)
	}
	if got := string(NewResponse().Jsonp("receive", input).GetBody()); got != "receive("+string(want)+");" {
		t.Errorf("JSONP 得到 %s，期望 receive(%s);", got, want)
	}
}
