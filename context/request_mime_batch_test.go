package context

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
)

// TestRequestMIMEBatchOrder 从公开的 Accept 匹配结果验证批量注册、同名覆盖与已有类型的位置。
func TestRequestMIMEBatchOrder(t *testing.T) {
	const report, table = "application/vnd.example.report", "application/vnd.example.table"
	const shadow, disabled = "application/vnd.example.shadow", "application/vnd.example.disabled"
	definitions := [][2]string{
		{"report", report}, {" report ", shadow}, {" table ", table}, {"empty", " , "}, {"  ", shadow},
	}
	for _, direction := range []string{"正向", "反向"} {
		if direction == "反向" {
			slices.Reverse(definitions)
		}
		stringsOnly := make(map[string]string)
		mixed := map[string]any{"report ": 42}
		for _, entry := range definitions {
			stringsOnly[entry[0]] = entry[1]
			mixed[entry[0]] = entry[1]
		}
		for _, input := range []struct {
			name  string
			batch any
		}{{"字符串", stringsOnly}, {"混合", mixed}} {
			t.Run(direction+input.name, func(t *testing.T) {
				const requests = 32
				for range requests {
					raw := httptest.NewRequest(http.MethodGet, "/", nil)
					request := newRequestForTest(t, raw).MimeType("empty", disabled).MimeType(input.batch)
					for _, check := range []struct{ accept, want string }{
						{table + ", " + report, "report"},
						{report, "report"},
						{table, "table"},
						{shadow, ""},
						{disabled, ""},
						{report + ", application/json", "json"},
					} {
						raw.Header.Set("Accept", check.accept)
						if got := request.Type(); got != check.want {
							t.Fatalf("Accept=%q 得到 %q，期望 %q", check.accept, got, check.want)
						}
					}
				}

				raw := httptest.NewRequest(http.MethodGet, "/", nil)
				raw.Header.Set("Accept", report+", "+table)
				// 先逐项登记 table，再登记 report，批量覆盖时应保留这两个已有位置。
				request := newRequestForTest(t, raw).MimeType("table", disabled).MimeType("report", disabled)
				if got := request.MimeType(input.batch).Type(); got != "table" {
					t.Fatalf("批量覆盖改变了已有类型顺序，得到 %q", got)
				}
			})
		}
	}
}

// TestRequestMIMEBatchConcurrentIsolation 验证并发批量注册的名称和优先级仅在所属请求内生效。
func TestRequestMIMEBatchConcurrentIsolation(t *testing.T) {
	const shared = "application/vnd.example.shared"
	raw := httptest.NewRequest(http.MethodGet, "/", nil)
	raw.Header.Set("Accept", shared)
	first, second, unchanged := newRequestForTest(t, raw), newRequestForTest(t, raw), newRequestForTest(t, raw)
	stringsOnly := map[string]string{"z": shared, "first": shared}
	mixed := map[string]any{"z": shared, "second": shared, "a": false}
	first.MimeType(stringsOnly)
	second.MimeType(mixed)
	const workers, iterations = 4, 32
	var group sync.WaitGroup
	for range workers {
		group.Go(func() {
			for range iterations {
				first.MimeType(stringsOnly)
				second.MimeType(mixed)
				if a, b, c := first.Type(), second.Type(), unchanged.Type(); a != "first" || b != "second" || c != "" {
					t.Errorf("请求间的批量类型匹配错误，得到 %q、%q、%q", a, b, c)
					return
				}
			}
		})
	}
	group.Wait()
}
