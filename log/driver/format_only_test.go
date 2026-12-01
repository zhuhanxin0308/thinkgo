package driver

import (
	"io"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/log"
)

// 对照使用相同的 Console 输出，仅改变第三方是否包裹内置驱动。
func BenchmarkConsoleStructuredDispatch(b *testing.B) {
	type wrappedConsole struct{ *Console }
	for _, wrapper := range []bool{false, true} {
		console, err := NewConsoleWithWriter(io.Discard)
		if err != nil {
			b.Fatal(err)
		}
		var driver log.Driver = console
		name := "内置"
		if wrapper {
			name, driver = "外部包装", &wrappedConsole{console}
		}
		b.Run(name, func(b *testing.B) {
			rows := make([]any, 32)
			for index := range rows {
				rows[index] = map[string]any{"订单": index}
			}
			fields := map[string]any{"rows": rows}
			logger := log.NewLog(driver)
			b.ReportAllocs()
			for b.Loop() {
				logger.InfoCtx("记录", fields)
				if err := logger.Flush(b.Context()); err != nil {
					b.Fatal(err)
				}
			}
			if err := logger.Close(); err != nil {
				b.Fatal(err)
			}
		})
	}
}
