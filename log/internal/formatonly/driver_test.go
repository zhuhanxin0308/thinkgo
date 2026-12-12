package formatonly_test

import (
	"bytes"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/log"
	"github.com/zhuhanxin0308/thinkgo/v3/log/driver"
	"github.com/zhuhanxin0308/thinkgo/v3/log/internal/formatonly"
)

type extendedConsoleDriver struct {
	*driver.Console
	received string
}

func (driver *extendedConsoleDriver) SaveEntries(entries []*log.LogEntry) error {
	for _, entry := range entries {
		data := entry.Context["fields"].(map[string]any)
		driver.received = data["order"].(string)
		data["order"] = "驱动私有修改"
	}
	return nil
}

// 内置消费者只读取冻结格式；嵌入它们的第三方驱动仍能读写自己独占的字段。
func TestOnlyExactBuiltinDriversMaySkipContextCopy(t *testing.T) {
	var output bytes.Buffer
	console, err := driver.NewConsoleWithWriter(&output)
	if err != nil {
		t.Fatal(err)
	}
	extended := &extendedConsoleDriver{Console: console}
	file := driver.NewFile(t.TempDir())
	if !formatonly.Match(console) || !formatonly.Match(file) || formatonly.Match(extended) || formatonly.Match(nil) {
		t.Fatal("只读格式化能力与具体驱动不匹配")
	}
	fields := map[string]any{"fields": map[string]any{"order": "原始订单"}}
	logger := log.NewLog(extended, console, file)
	logger.InfoCtx("下单", fields)
	if err := logger.Close(); err != nil {
		t.Fatal(err)
	}
	if extended.received != "原始订单" || !bytes.Contains(output.Bytes(), []byte("原始订单")) || bytes.Contains(output.Bytes(), []byte("驱动私有修改")) || fields["fields"].(map[string]any)["order"] != "原始订单" {
		t.Fatalf("扩展驱动和冻结格式之间隔离失败，输出 %q", output.String())
	}
}
