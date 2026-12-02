package log

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

type utf8LogLabel string

func TestLogMapInvalidUTF8KeysPreserveDistinctFields(t *testing.T) {
	const repetitions = 16
	invalidFirst, invalidSecond := string([]byte{0xff}), string([]byte{0xfe})
	for _, test := range []struct {
		name   string
		fields map[string]any
		want   map[string]any
	}{
		{
			name:   "根映射避让合法替换字符和字面占位符",
			fields: map[string]any{invalidFirst: "legacy", "\ufffd": "literal", "[UNSUPPORTED]_0": "reserved"},
			want:   map[string]any{"[UNSUPPORTED]_1": "legacy", "\ufffd": "literal", "[UNSUPPORTED]_0": "reserved"},
		},
		{
			name:   "两个非法文字键保留全部值",
			fields: map[string]any{invalidFirst: "z", invalidSecond: "a"},
			want:   map[string]any{"[UNSUPPORTED]_0": "a", "[UNSUPPORTED]_1": "z"},
		},
		{
			name:   "具名字符串映射同样保留合法文字",
			fields: map[string]any{"nested": map[utf8LogLabel]any{utf8LogLabel(invalidFirst): "legacy", "\ufffd": "literal"}},
			want:   map[string]any{"nested": map[string]any{"[UNSUPPORTED]_0": "legacy", "\ufffd": "literal"}},
		},
		{
			name:   "混合文字键同文但不同类型仍保留全部值",
			fields: map[string]any{"nested": map[any]any{invalidFirst: "plain", utf8LogLabel(invalidFirst): "named", "\ufffd": "literal"}},
			want:   map[string]any{"nested": map[string]any{"[UNSUPPORTED]_0": "named", "[UNSUPPORTED]_1": "plain", "\ufffd": "literal"}},
		},
		{
			name:   "非法原名仍用于递归脱敏",
			fields: map[string]any{"password" + invalidFirst: "private-value", "nested": map[utf8LogLabel]any{utf8LogLabel("token" + invalidSecond): "nested-private"}},
			want:   map[string]any{"[UNSUPPORTED]_0": logRedactedPlaceholder, "nested": map[string]any{"[UNSUPPORTED]_0": logRedactedPlaceholder}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			entry := &LogEntry{Context: test.fields}
			for range repetitions {
				assertUTF8LogSnapshot(t, entry, test.want)
			}
		})
	}
}

func assertUTF8LogSnapshot(t *testing.T, entry *LogEntry, want map[string]any) {
	t.Helper()
	if got := entry.SanitizedContext(); !reflect.DeepEqual(got, want) {
		t.Fatalf("脱敏投影丢失字段或改变字段归属：%#v", got)
	}
	_, encoded, found := strings.Cut(entry.FormatEntry(), " | ")
	if !found {
		t.Fatal("格式化输出缺少上下文")
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(encoded), &decoded); err != nil {
		t.Fatalf("上下文不是合法 JSON：%v", err)
	}
	if !reflect.DeepEqual(decoded, want) {
		t.Fatalf("JSON 解码后字段与脱敏视图不一致：%#v", decoded)
	}
}

func TestLogMapInvalidUTF8KeysKeepBudget(t *testing.T) {
	// 原名虽不写入 JSON，脱敏前仍须限制待处理的文字总量。
	key := strings.Repeat("k", maxLogContextBytes) + string([]byte{0xff})
	for _, fields := range []map[string]any{
		{key: "value"},
		{"nested": map[any]any{utf8LogLabel(key): "value"}},
	} {
		got := (&LogEntry{Context: fields}).SanitizedContext()
		if !reflect.DeepEqual(got, map[string]any{"log_context": logTruncatedPlaceholder}) {
			t.Fatal("非法文字键绕过上下文处理预算")
		}
	}
}

func TestLogMapInvalidUTF8KeysFreezeAcrossDrivers(t *testing.T) {
	first, second := newMockDriver(), newMockDriver()
	logger := NewLog(first, second)
	t.Cleanup(func() { _ = logger.Close() })
	key := string([]byte{0xff})
	nested := map[string]any{"name": "before", "token": "private-value"}
	fields := map[string]any{key: nested, "\ufffd": "literal"}
	if err := logger.RecordContext(context.Background(), "编码键快照", LevelInfo, fields); err != nil {
		t.Fatal(err)
	}
	nested["name"] = "after"
	if err := logger.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	left, right := first.allEntries(), second.allEntries()
	if len(left) != 1 || len(right) != 1 {
		t.Fatalf("两个驱动均应收到日志，实际为 %d/%d", len(left), len(right))
	}
	want := map[string]any{"[UNSUPPORTED]_0": map[string]any{"name": "before", "token": logRedactedPlaceholder}, "\ufffd": "literal"}
	assertUTF8LogSnapshot(t, left[0], want)
	assertUTF8LogSnapshot(t, right[0], want)
	if !reflect.DeepEqual(left[0].Context, want) || !reflect.DeepEqual(right[0].Context, want) {
		t.Fatal("实际驱动上下文与冻结快照不一致")
	}
	left[0].Context["[UNSUPPORTED]_0"].(map[string]any)["name"] = "driver mutation"
	assertUTF8LogSnapshot(t, left[0], want)
	assertUTF8LogSnapshot(t, right[0], want)
}
