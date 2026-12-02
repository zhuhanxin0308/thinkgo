package log

import (
	"context"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

type firstLogLabel string
type secondLogLabel string

type logKeyMustNotFormat struct{ id int }

func (logKeyMustNotFormat) String() string { panic("不能调用业务键的 String 方法") }

// 同名局部类型的显示名称不足以确定先后，冲突处理必须同时保留它们的值。
func firstLocalLogKey() any {
	type localLabel string
	return localLabel("status")
}

func secondLocalLogKey() any {
	type localLabel string
	return localLabel("status")
}

func TestLogMapTextConflictsHaveStableMeaning(t *testing.T) {
	const repetitions = 128
	for _, test := range []struct {
		name   string
		fields map[any]any
		want   string
	}{
		{
			name: "普通字符串优先且保留字面占位名",
			fields: map[any]any{
				"status": "paid", firstLogLabel("status"): "queued", secondLogLabel("status"): "pending",
				"[KEY_CONFLICT]_0": "literal", "[UNSUPPORTED]_0": "reserved", logKeyMustNotFormat{}: "unknown",
			},
			want: `{"[KEY_CONFLICT]_0":"literal","[KEY_CONFLICT]_1":{"key":"status","values":["pending","queued"]},"[UNSUPPORTED]_0":"reserved","[UNSUPPORTED]_1":"unknown","status":"paid"}`,
		},
		{
			name:   "纯具名字符串显式分组",
			fields: map[any]any{firstLogLabel("status"): "queued", secondLogLabel("status"): "pending"},
			want:   `{"status":{"key":"status","values":["pending","queued"]}}`,
		},
		{
			name:   "类型显示名相同仍保留全部值",
			fields: map[any]any{firstLocalLogKey(): "queued", secondLocalLogKey(): "pending"},
			want:   `{"status":{"key":"status","values":["pending","queued"]}}`,
		},
		{
			name:   "相同值保留重复项",
			fields: map[any]any{"status": "paid", firstLogLabel("status"): "pending", secondLogLabel("status"): "pending"},
			want:   `{"[KEY_CONFLICT]_0":{"key":"status","values":["pending","pending"]},"status":"paid"}`,
		},
		{
			name: "非文字键不调用业务格式化方法",
			fields: map[any]any{
				"status": "paid", firstLogLabel("status"): map[logKeyMustNotFormat]string{{id: 1}: "z", {id: 2}: "a"},
				9: "number", false: "boolean",
			},
			want: `{"[KEY_CONFLICT]_0":{"key":"status","values":[{"[UNSUPPORTED]_0":"a","[UNSUPPORTED]_1":"z"}]},"[UNSUPPORTED]_0":"boolean","[UNSUPPORTED]_1":"number","status":"paid"}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			entry := &LogEntry{Context: map[string]any{"order": test.fields}}
			for range repetitions {
				value := entry.SanitizedContext()["order"]
				encoded, err := json.Marshal(value)
				if err != nil || string(encoded) != test.want {
					t.Fatalf("同一输入改变了字段归属或丢失冲突值：%s，错误=%v", encoded, err)
				}
				if text := entry.FormatEntry(); !strings.HasSuffix(text, ` | {"order":`+test.want+`}`) {
					t.Fatalf("格式化入口未保持相同冲突合同：%s", text)
				}
			}
		})
	}
}

func TestLogMapConflictGroupsKeepRedactionAndSnapshotIsolation(t *testing.T) {
	first, second := newMockDriver(), newMockDriver()
	logger := NewLog(first, second)
	t.Cleanup(func() { _ = logger.Close() })
	nested := map[string]any{"name": "before", "token": "nested-secret"}
	fields := map[string]any{"order": map[any]any{
		"status": "paid", firstLogLabel("status"): nested,
		"api_key": "plain-secret", firstLogLabel("api_key"): "named-secret",
	}}
	if err := logger.RecordContext(context.Background(), "冲突快照", LevelInfo, fields); err != nil {
		t.Fatal(err)
	}
	nested["name"] = "after"
	if err := logger.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	left, right := first.allEntries(), second.allEntries()
	if len(left) != 1 || len(right) != 1 {
		t.Fatalf("两个驱动都应收到同一日志：%d/%d", len(left), len(right))
	}
	before := right[0].FormatEntry()
	if strings.Contains(before, "secret") || strings.Contains(before, "after") || !strings.Contains(before, "before") {
		t.Fatalf("冲突分组绕过脱敏或冻结边界：%s", before)
	}
	order := left[0].Context["order"].(map[string]any)
	group := order["[KEY_CONFLICT]_1"].(map[string]any)
	group["values"].([]any)[0].(map[string]any)["name"] = "driver mutation"
	if right[0].FormatEntry() != before || left[0].FormatEntry() != before || strings.Contains(marshalSanitizedContext(right[0].SanitizedContext()), "driver mutation") {
		t.Fatal("一个驱动对冲突分组的修改污染了其他驱动或冻结输出")
	}
	apiGroup := right[0].SanitizedContext()["order"].(map[string]any)["[KEY_CONFLICT]_0"].(map[string]any)
	if apiGroup["key"] != "api_key" || !reflect.DeepEqual(apiGroup["values"], []any{logRedactedPlaceholder}) {
		t.Fatalf("敏感冲突值必须按原始键脱敏：%v", apiGroup)
	}
}

func TestLogMapConflictBudgetsAndUnambiguousKeys(t *testing.T) {
	const excessiveNodes = maxLogContextNodes + 1
	large := make(map[any]any, excessiveNodes)
	for index := range excessiveNodes {
		large[index] = "value"
	}
	longKey := strings.Repeat("k", maxLogContextBytes)
	for _, fields := range []map[string]any{
		{"fields": large},
		{"fields": map[any]any{longKey: "plain", firstLogLabel(longKey): "named"}},
	} {
		entry := &LogEntry{Context: fields}
		if got := entry.SanitizedContext(); !reflect.DeepEqual(got, map[string]any{"log_context": logTruncatedPlaceholder}) {
			t.Fatal("超预算混合映射必须在分组前整体截断")
		}
	}
	stamp := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	entry := &LogEntry{Context: map[string]any{
		"named":  map[firstLogLabel]any{"status": "paid", "time": stamp},
		"number": map[int]string{7: "seven"}, "boolean": map[bool]string{true: "yes"},
	}}
	want := `{"boolean":{"true":"yes"},"named":{"status":"paid","time":"2026-12-02T00:00:00Z"},"number":{"7":"seven"}}`
	if got := marshalSanitizedContext(entry.Context); got != want {
		t.Fatalf("无冲突映射的既有规则不应变化：%s", got)
	}
}

// JSON 数字和时间文本可以相同，驱动看到的原生值与嵌套值仍需稳定归属。
func TestLogMapConflictNativeValues(t *testing.T) {
	const name = "status"
	instant := time.Date(2026, 12, 2, 1, 0, 0, 0, time.UTC)
	for _, pair := range [][2]any{
		{int(1), int64(1)},
		{map[string]any{"v": []any{int64(1)}}, map[string]any{"v": []any{uint64(1)}}},
		{instant, instant.Format(time.RFC3339)},
		{instant.In(time.FixedZone("east", 0)), instant.In(time.FixedZone("west", 0))},
		{string([]byte{0xff}), string([]byte{0xfe})},
	} {
		fields := map[string]any{name: map[any]any{firstLocalLogKey(): pair[0], secondLocalLogKey(): pair[1]}}
		var previous []any
		for range 128 {
			root := (&LogEntry{Context: fields}).SanitizedContext()[name].(map[string]any)
			group, ok := root[name].(map[string]any)
			if !ok {
				t.Fatal("同名文字键缺少冲突分组")
			}
			got := group["values"].([]any)
			if !reflect.DeepEqual(got, pair[:]) && !reflect.DeepEqual(got, []any{pair[1], pair[0]}) {
				t.Fatal("冲突分组改变了原生值")
			}
			if previous != nil && !reflect.DeepEqual(got, previous) {
				t.Fatalf("同一输入的原生冲突值发生换位：%T/%T", pair[0], pair[1])
			}
			previous = got
		}
	}
}

func TestLogConflictGroupsChargeExtraMetadata(t *testing.T) {
	// 两条原键在预算内，分组再保存一次相同字段名时超过剩余字节。
	name := strings.Repeat("k", maxLogContextBytes/(2*logJSONEscapeExpansion)-100)
	entry := &LogEntry{Context: map[string]any{"fields": map[any]any{
		name: true, firstLogLabel(name): false,
	}}}
	if got := entry.SanitizedContext(); !reflect.DeepEqual(got, map[string]any{"log_context": logTruncatedPlaceholder}) {
		t.Fatal("冲突分组中的字段名必须计入上下文预算")
	}
	// 根映射、接口包装和内层映射合计三个节点，每个内层布尔字段再用两个。
	const flatLimit = (maxLogContextNodes - 3) / 2
	fields := map[any]any{"status": true, firstLogLabel("status"): false}
	for i := len(fields); i < flatLimit; i++ {
		fields[strconv.Itoa(i)] = true
	}
	entry.Context = map[string]any{"fields": fields}
	if got := entry.SanitizedContext(); !reflect.DeepEqual(got, map[string]any{"log_context": logTruncatedPlaceholder}) {
		t.Fatal("新增冲突对象和数组必须计入节点预算")
	}
	delete(fields, firstLogLabel("status"))
	fields["distinct"] = false
	if got := entry.SanitizedContext()["fields"].(map[string]any); len(got) != flatLimit {
		t.Fatal("相同规模的无冲突映射应在预算内")
	}
	// 输入每层只有接口和映射，投影后的分组另外包裹了对象及值数组。
	var deep any = "leaf"
	for range maxLogContextDepth/3 + 1 {
		deep = map[any]any{firstLogLabel("step"): deep, secondLogLabel("step"): false}
	}
	entry.Context = map[string]any{"fields": deep}
	if got := entry.SanitizedContext(); !reflect.DeepEqual(got, map[string]any{"log_context": logTruncatedPlaceholder}) {
		t.Fatal("冲突产生的输出树同样要受深度预算约束")
	}
}
