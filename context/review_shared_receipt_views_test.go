package context_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	think "github.com/zhuhanxin0308/thinkgo/v3/context"
)

type reviewReceiptViews []bool

func (q reviewReceiptViews) IsZero() bool {
	if cap(q) == 0 {
		return true
	}
	slot := &q[:cap(q)][0]
	issued := *slot
	*slot = true
	return issued
}

// 预览与收据是同一登记位的两个视图。先展示预览，即应在同一响应中省略已登记的收据。
func TestReviewJSONOverlappingReceiptViews(t *testing.T) {
	type clock struct{ At time.Time }
	type document struct {
		*clock
		Preview reviewReceiptViews `json:"preview,omitzero"`
		Receipt reviewReceiptViews `json:"receipt,omitzero"`
	}
	makeDoc := func(at time.Time) document {
		slots := reviewReceiptViews{false}
		return document{&clock{at}, slots[:0], slots[:1]}
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	control, err := json.Marshal(makeDoc(at.UTC()))
	if err != nil {
		t.Fatal(err)
	}
	type output struct {
		Preview json.RawMessage
		Receipt json.RawMessage
	}
	var want output
	if err := json.Unmarshal(control, &want); err != nil || string(want.Preview) != "[]" || want.Receipt != nil {
		t.Fatalf("原生 UTC 对照：%s，错误=%v", control, err)
	}
	for _, endpoint := range []string{"Json", "Jsonp"} {
		t.Run(endpoint, func(t *testing.T) {
			var response *think.Response
			if endpoint == "Json" {
				response = think.NewResponse().Json(makeDoc(at))
			} else {
				response = think.NewResponse().Jsonp("onReceipt", makeDoc(at))
			}
			body := string(response.GetBody())
			payload := body
			if endpoint == "Jsonp" {
				var ok bool
				payload, ok = strings.CutPrefix(payload, "onReceipt(")
				if !ok || !strings.HasSuffix(payload, ");") {
					t.Fatalf("JSONP 包装无效：%s", body)
				}
				payload = strings.TrimSuffix(payload, ");")
			}
			var got output
			if err := json.Unmarshal([]byte(payload), &got); err != nil || response.Error() != nil ||
				string(got.Preview) != string(want.Preview) || string(got.Receipt) != string(want.Receipt) {
				t.Fatalf("原生 UTC 对照=%s，响应=%s，响应错误=%v，解码错误=%v", control, body, response.Error(), err)
			}
			t.Logf("原生 UTC 对照=%s，响应=%s", control, body)
		})
	}
}
