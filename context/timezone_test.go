package context

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

type responseTimezonePayload struct {
	CreatedAt time.Time `json:"created_at"`
}

type cyclicTimezonePayload struct {
	Next      *cyclicTimezonePayload `json:"next"`
	CreatedAt time.Time              `json:"created_at"`
}

// 普通值遵循标准 JSON；循环错误来自标准库，失败不会修改输入。
func TestMarshalJSONPreservesNativeValuesAndCycleError(t *testing.T) {
	input := map[string]any{"name": "thinkgo", "items": []string{"one", "two"}}
	got, err := MarshalJSON(input)
	want, nativeErr := json.Marshal(input)
	if err != nil || nativeErr != nil || string(got) != string(want) {
		t.Fatalf("普通值编码不一致：%s，%s，%v，%v", got, want, err, nativeErr)
	}
	at := time.Date(2026, 7, 30, 12, 0, 0, 0, time.FixedZone("CST", 8*60*60))
	cycle := &cyclicTimezonePayload{CreatedAt: at}
	cycle.Next = cycle
	wire, err := MarshalJSON(cycle)
	var unsupported *json.UnsupportedValueError
	if !errors.As(err, &unsupported) || len(wire) != 0 || cycle.Next != cycle || cycle.CreatedAt != at {
		t.Fatalf("循环错误、部分输出或输入身份不正确：输出=%s，错误=%v", wire, err)
	}
}

// TestJSONResponseNormalizesTimesToUTC 验证 JSON 响应中的时间统一输出为带 Z 的 RFC3339 UTC。
func TestJSONResponseNormalizesTimesToUTC(t *testing.T) {
	location, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("加载测试时区失败: %v", err)
	}

	value := time.Date(2026, time.July, 25, 0, 30, 0, 0, location)
	response := NewResponse().Json(map[string]interface{}{
		"payload": responseTimezonePayload{CreatedAt: value},
		"items":   []time.Time{value},
	})
	body := string(response.GetBody())
	if !strings.Contains(body, `"created_at":"2026-07-24T16:30:00Z"`) {
		t.Fatalf("结构体时间未统一为 UTC: %s", body)
	}
	if !strings.Contains(body, `"items":["2026-07-24T16:30:00Z"]`) {
		t.Fatalf("数组时间未统一为 UTC: %s", body)
	}
	if strings.Contains(body, "+08:00") {
		t.Fatalf("JSON 响应不应继续暴露应用本地偏移: %s", body)
	}
}

// TestJSONPResponseNormalizesPointerTimesToUTC 验证 JSONP 响应中的指针时间也遵循 UTC 协议。
func TestJSONPResponseNormalizesPointerTimesToUTC(t *testing.T) {
	location, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("加载测试时区失败: %v", err)
	}

	value := time.Date(2026, time.July, 25, 0, 30, 0, 0, location)
	response := NewResponse().Jsonp("callback", map[string]interface{}{"created_at": &value})
	body := string(response.GetBody())
	if !strings.Contains(body, `callback({"created_at":"2026-07-24T16:30:00Z"});`) {
		t.Fatalf("JSONP 指针时间未统一为 UTC: %s", body)
	}
}
