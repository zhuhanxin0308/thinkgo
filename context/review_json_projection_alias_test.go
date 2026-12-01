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
