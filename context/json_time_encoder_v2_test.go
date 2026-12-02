//go:build goexperiment.jsonv2

package context

import (
	"encoding/json/jsontext"
	"errors"
	"testing"
	"time"
)

type streamedSettlementDay struct {
	At       time.Time
	fallback bool
	called   func()
}

func (v *streamedSettlementDay) MarshalJSONTo(enc *jsontext.Encoder) error {
	v.called()
	if v.fallback {
		return errors.ErrUnsupported
	}
	return enc.WriteToken(jsontext.String(v.At.Format(time.DateOnly)))
}

// 业务方法取得原始日期，主动回退时由标准库递归编码时间字段。
func TestJSONTimePreservesStreamingFallback(t *testing.T) {
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("local", 8*60*60))
	for _, fallback := range []bool{false, true} {
		calls := 0
		in := &streamedSettlementDay{at, fallback, func() { calls++ }}
		want := `"2026-07-25"`
		if fallback {
			want = `{"At":"2026-07-24T16:30:00Z"}`
		}
		if got := string(NewResponse().Json(in).GetBody()); got != want || calls != 1 || in.At != at {
			t.Errorf("流式方法回退 %t，输出 %s，调用 %d 次，期望 %s", fallback, got, calls, want)
		}
	}
}
