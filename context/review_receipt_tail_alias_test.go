package context_test

import (
	"encoding/json"
	"testing"
	"time"

	think "github.com/zhuhanxin0308/thinkgo/v3/context"
)

type receiptTailReview struct {
	ID     string
	issued bool
}

func (r *receiptTailReview) IsZero() bool {
	issued := r.issued
	r.issued = true
	return issued
}

type queuedReceiptReview []*receiptTailReview

type bookingReceipts []struct {
	Opens   time.Time
	Receipt *receiptTailReview
}

func (q bookingReceipts) IsZero() bool {
	if len(q) == cap(q) {
		return true
	}
	slot := q[:cap(q)][len(q)]
	_, offset := slot.Opens.Zone()
	return offset == 0 || slot.Receipt.IsZero()
}

// 只有私有队列的首个可见时段需要转换，预留区引用的公开收据仍属于业务对象。
func TestJSONTimePrivateQueueRetainsPublicReceipt(t *testing.T) {
	type dispatch struct {
		Queue bookingReceipts `json:"queue,omitzero"`
	}
	type report struct {
		*dispatch
		Receipt *receiptTailReview `json:"receipt,omitzero"`
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("预约当地", 8*60*60))
	makeDoc := func(visible time.Time) report {
		r := &receiptTailReview{ID: "R"}
		queue := make(bookingReceipts, 2)
		queue[0].Opens = visible
		queue[1].Opens, queue[1].Receipt = at, r
		return report{&dispatch{queue[:1]}, r}
	}
	native, input := makeDoc(at.UTC()), makeDoc(at)
	want, err := json.Marshal(native)
	if err != nil || !native.Receipt.issued {
		t.Fatalf("原生预约应使用同一收据：%s/%v", want, err)
	}
	got := think.NewResponse().Json(input)
	if got.Error() != nil || string(got.GetBody()) != string(want) || !input.Receipt.issued {
		t.Errorf("私有队列 %s/%v，原生 %s，原收据已登记=%t", got.GetBody(), got.Error(), want, input.Receipt.issued)
	}
}

// 私有时间投影保留原队列的预留时段。公开时间触发既有快照时，队列仅保留可见元素。
func TestJSONTimeReservedScheduleRetainsLocalTimeAndReceipt(t *testing.T) {
	type dispatch struct{ At time.Time }
	type report struct {
		*dispatch
		Queue   bookingReceipts    `json:"queue,omitzero"`
		Receipt *receiptTailReview `json:"receipt,omitzero"`
		Updated *time.Time         `json:"updated,omitempty"`
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("预约当地", 8*60*60))
	for _, snapshot := range []bool{false, true} {
		makeDoc := func(visible time.Time) report {
			r := &receiptTailReview{ID: "R"}
			queue := make(bookingReceipts, 1)
			queue[0].Opens, queue[0].Receipt = at, r
			doc := report{dispatch: &dispatch{visible}, Queue: queue[:0], Receipt: r}
			if snapshot {
				doc.Updated = &visible
			}
			return doc
		}
		native := makeDoc(at.UTC())
		if snapshot {
			native.Queue = native.Queue[:0:0]
		}
		want, err := json.Marshal(native)
		if err != nil || !native.Receipt.issued {
			t.Fatalf("原生预约应登记收据：%s/%v", want, err)
		}
		input := makeDoc(at)
		value := think.NormalizeJSONTimes(input)
		if input.Receipt.issued || input.Queue[:1][0].Opens != at {
			t.Fatal("规范化提前执行了业务方法或改写了预留时间")
		}
		got, err := json.Marshal(value)
		if err != nil || string(got) != string(want) || input.Receipt.issued == snapshot {
			t.Errorf("快照=%t，输出 %s/%v，原生 %s，原收据已登记=%t", snapshot, got, err, want, input.Receipt.issued)
		}
	}
}

func (q queuedReceiptReview) IsZero() bool {
	if len(q) == cap(q) {
		return true
	}
	return q[:cap(q)][len(q)].IsZero()
}

// 切片预留区和公开字段都引用同一张收据。队列先行登记后，该收据不能在同一响应重复出现。
func TestReviewSliceCapacityTailSharesPublicReceipt(t *testing.T) {
	type dispatch struct{ At time.Time }
	type report struct {
		*dispatch
		Queue   queuedReceiptReview `json:"queue,omitzero"`
		Receipt *receiptTailReview  `json:"receipt,omitzero"`
	}
	makeDoc := func(at time.Time) report {
		receipt := &receiptTailReview{ID: "R"}
		queue := queuedReceiptReview{receipt}
		return report{&dispatch{at}, queue[:0], receipt}
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	want, err := json.Marshal(makeDoc(at.UTC()))
	if err != nil {
		t.Fatal(err)
	}
	got := think.NewResponse().Json(makeDoc(at))
	var raw, normalized map[string]json.RawMessage
	if got.Error() != nil || json.Unmarshal(want, &raw) != nil || json.Unmarshal(got.GetBody(), &normalized) != nil ||
		string(raw["queue"]) != "[]" || raw["receipt"] != nil || string(normalized["queue"]) != "[]" || normalized["receipt"] != nil {
		t.Fatalf("原生=%s，实际=%s，错误=%v", want, got.GetBody(), got.Error())
	}
}
