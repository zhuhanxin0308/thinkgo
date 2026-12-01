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

type issuedReceiptMap map[string]any

func (r issuedReceiptMap) IsZero() bool {
	issued := r["issued"].(bool)
	r["issued"] = true
	return issued
}

type issuedReceiptList []any

func (r issuedReceiptList) IsZero() bool {
	issued := r[0].(bool)
	r[0] = true
	return issued
}

func sharedReceiptDocument[T interface{ IsZero() bool }](at time.Time, ticket T) any {
	type dispatch struct {
		At     time.Time
		Ticket T `json:"ticket,omitzero"`
	}
	return &struct {
		*dispatch
		Receipt interface{ IsZero() bool } `json:"receipt,omitzero"`
	}{&dispatch{at, ticket}, ticket}
}

// 映射和切片的值接收者可以更新底层收据。仅私有时间需要投影时，记账结果应与原生相同。
func TestJSONTimeSharesMapAndSliceOmissionReceivers(t *testing.T) {
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	for _, tc := range []struct {
		name     string
		document func(time.Time) (any, func() bool)
	}{
		{"映射", func(at time.Time) (any, func() bool) {
			r := issuedReceiptMap{"issued": false}
			return sharedReceiptDocument(at, r), func() bool { return r["issued"].(bool) }
		}},
		{"切片", func(at time.Time) (any, func() bool) {
			r := issuedReceiptList{false}
			return sharedReceiptDocument(at, r), func() bool { return r[0].(bool) }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			native, nativeIssued := tc.document(at.UTC())
			want, err := json.Marshal(native)
			if err != nil {
				t.Fatal(err)
			}
			input, issued := tc.document(at)
			got := NewResponse().Json(input)
			if got.Error() != nil || string(got.GetBody()) != string(want) || issued() != nativeIssued() {
				t.Errorf("收据输出 %s/%v，原生输出 %s，源收据已记账=%t", got.GetBody(), got.Error(), want, issued())
			}
		})
	}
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
		if _, err := json.Marshal(invoice); err != nil || !receipt.quoted {
			t.Fatalf("原生省略判断没有登记收据：%v", err)
		}
		receipt.quoted = false
		response := NewResponse().Json(invoice)
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(response.GetBody(), &fields); err != nil {
			t.Fatal(err)
		}
		if response.Error() != nil || len(fields) != 2 || string(fields[want]) != `{"ID":"R"}` ||
			string(fields["At"]) != `"2026-07-24T16:30:00Z"` || !receipt.quoted {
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
	if _, err := json.Marshal(doc); err != nil || !receipt.quoted {
		t.Fatalf("原生省略判断没有登记收据：%v", err)
	}
	receipt.quoted = false
	response := NewResponse().Json(doc)
	want := `{"At":"2026-07-24T16:30:00Z","ticket":{"ID":"R"},"Lines":[{}]}`
	if response.Error() != nil || string(response.GetBody()) != want || !receipt.quoted {
		t.Fatalf("切片中的收据失去共享状态：%s，源对象 %+v，错误 %v", response.GetBody(), receipt, response.Error())
	}
}
