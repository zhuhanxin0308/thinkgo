package context

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"
)

type SettlementStart struct {
	Start time.Time `json:"start"`
}

func (v *SettlementStart) MarshalJSON() ([]byte, error) {
	return json.Marshal(v.Start.Format(time.DateOnly))
}

type SettlementEnd struct {
	End time.Time `json:"end"`
}

type settlementMap map[string]time.Time

func (*settlementMap) MarshalJSON() ([]byte, error) {
	return []byte(`"业务字段"`), nil
}

func (v *SettlementEnd) MarshalJSON() ([]byte, error) {
	return json.Marshal(v.End.Format(time.DateOnly))
}

// 外层同名方法冲突时，标准库展开匿名字段；显式命名的字段仍调用编码器。
func TestJSONTimeDistinguishesPromotedFieldsFromEncoders(t *testing.T) {
	type period struct {
		SettlementStart
		SettlementEnd
	}
	type taggedPeriod struct {
		*SettlementStart
		*SettlementEnd `json:"billing_end,omitempty"`
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("local", 8*60*60))
	start, end := SettlementStart{at}, SettlementEnd{at}
	assertJSONTimeResponses(t, &period{start, end}, &period{SettlementStart{at.UTC()}, SettlementEnd{at.UTC()}})
	assertJSONTimeResponses(t, &taggedPeriod{&start, &end}, &taggedPeriod{&SettlementStart{at.UTC()}, &end})
	if start.Start != at || end.End != at {
		t.Fatal("展开匿名指针字段时不能修改原对象")
	}
}

// 标签语法随标准库构建模式变化；仅在实际展开时普通字段才应使用 UTC。
func TestJSONTimeUsesActiveFieldTagSemantics(t *testing.T) {
	type symbolTag struct {
		SettlementStart `json:"🗓"`
		SettlementEnd   `json:"last"`
	}
	type explicitEmbed struct {
		Part SettlementStart `json:",embed"`
	}
	type explicitMap struct {
		Part settlementMap `json:",embed"`
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("local", 8*60*60))
	for _, payload := range []func(time.Time) any{
		func(start time.Time) any { return &symbolTag{SettlementStart{start}, SettlementEnd{at}} },
		func(start time.Time) any { return &explicitEmbed{SettlementStart{start}} },
		func(start time.Time) any { return &explicitMap{settlementMap{"start": start}} },
	} {
		in := payload(at)
		wire, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		want := in
		if bytes.Contains(wire, []byte(`"start":`)) {
			want = payload(at.UTC())
		}
		assertJSONTimeResponses(t, in, want)
	}
}
