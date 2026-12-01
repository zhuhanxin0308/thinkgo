package context

import (
	"encoding/json"
	"testing"
	"time"
)

type reviewReceipt struct {
	ID     string
	quoted bool
}

func (r *reviewReceipt) IsZero() bool {
	alreadyQuoted := r.quoted
	r.quoted = true
	return alreadyQuoted
}

// 两个字段可合法引用同一收据。原生 IsZero 在同一快照实例上观察到第一次调用，同一收据只输出一次。
func TestReviewProjectedFieldsRetainSharedReceiver(t *testing.T) {
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("本地", 8*60*60))
	type invoice struct {
		*reviewPrivateClock
		Updated    time.Time
		Receipt    *reviewReceipt `json:"receipt,omitzero"`
		SameTicket *reviewReceipt `json:"duplicate,omitzero"`
	}
	receipt := &reviewReceipt{ID: "R"}
	input := &invoice{&reviewPrivateClock{at}, at, receipt, receipt}
	wire, err := json.Marshal(NormalizeJSONTimes(input))
	var fields map[string]json.RawMessage
	if err == nil {
		err = json.Unmarshal(wire, &fields)
	}
	if err != nil || string(fields["receipt"]) != `{"ID":"R"}` || fields["duplicate"] != nil || receipt.quoted {
		t.Fatalf("共享收据失去身份或修改了输入：输出=%s，输入=%+v，错误=%v", wire, receipt, err)
	}
}

// 同一收据在私有提升路径与公开接口上应共享省略状态。两种字段顺序都只能输出第一份收据。
func TestJSONTimePrivateAndPublicFieldsShareOmissionReceiver(t *testing.T) {
	type dispatch struct {
		At     time.Time
		Ticket *reviewReceipt `json:"ticket,omitzero"`
	}
	type zeroer interface{ IsZero() bool }
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("本地", 8*60*60))
	for _, firstPrivate := range []bool{true, false} {
		receipt := &reviewReceipt{ID: "R"}
		part := &dispatch{at, receipt}
		var invoice any
		want := "receipt"
		if firstPrivate {
			invoice = &struct {
				*dispatch
				Receipt zeroer `json:"receipt,omitzero"`
			}{part, receipt}
			want = "ticket"
		} else {
			invoice = &struct {
				Receipt zeroer `json:"receipt,omitzero"`
				*dispatch
			}{receipt, part}
		}
		response := NewResponse().Json(invoice)
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(response.GetBody(), &fields); err != nil {
			t.Fatal(err)
		}
		if response.Error() != nil || len(fields) != 2 || string(fields[want]) != `{"ID":"R"}` ||
			string(fields["At"]) != `"2026-07-24T16:30:00Z"` || receipt.quoted {
			t.Errorf("首个收据字段 %s，实际响应 %s，源对象 %+v，错误 %v", want, response.GetBody(), receipt, response.Error())
		}
	}
}

// 普通切片可由标准库整段编码，切片内部的收据仍与私有提升字段共享同一个实例。
func TestJSONTimeDelegatedSliceSharesOmissionReceiver(t *testing.T) {
	type dispatch struct {
		At     time.Time
		Ticket *reviewReceipt `json:"ticket,omitzero"`
	}
	type line struct {
		Receipt interface{ IsZero() bool } `json:"receipt,omitzero"`
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("本地", 8*60*60))
	receipt := &reviewReceipt{ID: "R"}
	doc := struct {
		*dispatch
		Lines []line
	}{&dispatch{at, receipt}, []line{{receipt}}}
	response := NewResponse().Json(doc)
	want := `{"At":"2026-07-24T16:30:00Z","ticket":{"ID":"R"},"Lines":[{}]}`
	if response.Error() != nil || string(response.GetBody()) != want || receipt.quoted {
		t.Fatalf("切片中的收据失去共享状态：%s，源对象 %+v，错误 %v", response.GetBody(), receipt, response.Error())
	}
}
