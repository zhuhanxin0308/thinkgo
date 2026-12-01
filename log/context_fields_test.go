package log

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// 格式化与驱动视图都应保留邻接的合法时间、业务字段和脱敏结果。
func TestStructuredFieldsSurviveUnencodableTime(t *testing.T) {
	valid := time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
	invalid := valid.Add(time.Second)
	fields := map[string]any{
		"times": []any{valid, &invalid, time.Date(2026, 1, 1, 0, 0, 0, 0, time.FixedZone("", 24*60*60))},
		"name":  "订单", "password": "隐藏值",
	}
	raw := &LogEntry{Context: fields}
	driver := newMockDriver()
	logger := NewLog(driver)
	logger.InfoCtx("时间", fields)
	if err := logger.Close(); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []*LogEntry{raw, driver.allEntries()[0]} {
		values := entry.SanitizedContext()
		times := values["times"].([]any)
		if times[0] != valid || times[1] != logUnsupportedValue || times[2] != logUnsupportedValue {
			t.Errorf("时间字段应按各自的表示范围处理: %v", times)
		}
		text := entry.FormatEntry()
		if !strings.Contains(text, "订单") || !strings.Contains(text, "9999-12-31") || !strings.Contains(text, logRedactedPlaceholder) || strings.Contains(text, "隐藏值") {
			t.Errorf("单个无效时间污染了整条日志: %s", text)
		}
	}
}

// 合法业务键与内部占位符可以同名；混合映射中不可表示的键也不能覆盖它们。
func TestStructuredFieldsKeepLiteralPlaceholderKeys(t *testing.T) {
	type label string
	type marker struct{}
	const reserved = "[UNSUPPORTED]"
	fields := map[string]any{
		reserved: 1, reserved + "_0": 2,
		"nested": map[any]any{label(reserved): 3, reserved + "_0": 4, marker{}: 5, "password": "隐藏值"},
	}
	driver := newMockDriver()
	logger := NewLog(driver)
	logger.InfoCtx("字段", fields)
	if err := logger.Close(); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []*LogEntry{{Context: fields}, driver.allEntries()[0]} {
		values := entry.SanitizedContext()
		nested := values["nested"].(map[string]any)
		if values[reserved] != 1 || values[reserved+"_0"] != 2 || nested[reserved] != 3 || nested[reserved+"_0"] != 4 || nested[reserved+"_1"] != 5 || nested["password"] != logRedactedPlaceholder {
			t.Fatalf("字段丢失或脱敏失败: %#v", values)
		}
		if text := entry.FormatEntry(); strings.Contains(text, "隐藏值") || !strings.Contains(text, reserved+"_1") {
			t.Fatalf("格式化结果与字段视图不一致: %s", text)
		}
	}
}

// 注册和查找须共用名称规则。多层别名依然只向每个实际驱动通知或汇总一次。
func TestChannelAliasLocationCloseAndLookup(t *testing.T) {
	root, child, leaf := NewLog(), NewLog(), NewLog()
	fail := errors.New("叶子关停失败")
	counter := &countingCloseDriver{closeErr: fail}
	leaf.SetFallbackWriter(io.Discard)
	if err := leaf.AddDriver(counter); err != nil {
		t.Fatal(err)
	}
	calls := 0
	if err := leaf.AddDriver(&reentrantTimezoneDriver{apply: func() { calls++ }}); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]*Log{{root, child}, {child, leaf}} {
		for _, name := range []string{"\u2003订单 ", "别名"} {
			if err := pair[0].RegisterChannel(name, pair[1]); err != nil {
				t.Fatal(err)
			}
			if pair[0].Channel(name) != pair[1] || pair[0].Channel(strings.TrimSpace(name)) != pair[1] {
				t.Errorf("不能通过注册名称查找通道 %q", name)
			}
		}
	}
	calls = 0
	root.SetLocation(time.FixedZone("应用时区", 8*60*60))
	if calls != 1 {
		t.Errorf("一个叶驱动收到 %d 次稳定时区更新", calls)
	}
	err := root.Close()
	if !errors.Is(err, fail) || strings.Count(err.Error(), fail.Error()) != 1 || counter.closeCount() != 1 || root.Close() != err {
		t.Fatalf("共享通道错误及关闭次数应唯一: %v", err)
	}
}
