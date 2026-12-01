package context

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"
)

// 两种标准库决定各自是否支持 format；投影不能使原有的 nil 集合表示发生变化。
func TestReviewProjectedCollectionFormat(t *testing.T) {
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("本地", 8*60*60))
	type collection struct {
		*reviewPrivateClock
		Items  []any          `json:"items,format:emitempty"`
		Labels map[string]any `json:"labels,format:emitempty"`
	}
	want, wantErr := json.Marshal(collection{reviewPrivateClock: &reviewPrivateClock{at.UTC()}})
	got, err := json.Marshal(NormalizeJSONTimes(collection{reviewPrivateClock: &reviewPrivateClock{at}}))
	if wantErr != nil {
		if err == nil {
			t.Fatalf("原生拒绝的格式选项未被拒绝：%s", got)
		}
		return
	}
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("有私有嵌入后标签表示改变：得到 %s，期望 %s", got, want)
	}
}

// 调用者可复用规范化值并显式要求不转义 HTML；输出须遵循活动编码器配置。
func TestReviewProjectedStringRetainsJSONEncoderEscapeOption(t *testing.T) {
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("本地", 8*60*60))
	type label struct {
		*reviewPrivateClock
		Label string
	}
	var got, want bytes.Buffer
	for _, tc := range []struct {
		dst *bytes.Buffer
		v   any
	}{{&got, NormalizeJSONTimes(label{&reviewPrivateClock{at}, "<订单>&"})}, {&want, label{&reviewPrivateClock{at.UTC()}, "<订单>&"}}} {
		e := json.NewEncoder(tc.dst)
		e.SetEscapeHTML(false)
		if err := e.Encode(tc.v); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Contains(want.Bytes(), []byte(`"Label":"<订单>&"`)) || !bytes.Contains(got.Bytes(), []byte(`"Label":"<订单>&"`)) {
		t.Errorf("得到 %s，期望 %s", got.Bytes(), want.Bytes())
	}
}
