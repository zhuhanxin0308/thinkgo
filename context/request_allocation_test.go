package context

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
)

const requestAllocationPayload = 1 << 20

var (
	requestAllSink     map[string]any
	requestContentSink string
	requestHasSink     bool
)

// 取预热后连续三次的最小分配量，留出半份负载容纳小对象，检出一次额外的整份正文复制。
func TestRequestAccessorsCopyOnlyTransferredPayload(t *testing.T) {
	payload := bytes.Repeat([]byte{'z'}, requestAllocationPayload)
	req := MustNewRequest(httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(payload))).
		WithGet(map[string]any{"binary": payload})
	override := MustNewRequest(httptest.NewRequest(http.MethodPost, "/", nil)).
		WithInput(string(payload)).WithPost(map[string]any{"binary": payload})
	for _, tc := range []struct {
		name   string
		copies uint64
		read   func()
	}{
		{"快照", 1, func() { requestAllSink = req.All() }},
		{"查询存在性", 0, func() { requestHasSink = req.Has("binary") }},
		{"正文存在性", 0, func() { requestHasSink = override.Has("binary") }},
		{"原始正文", 1, func() { requestContentSink = req.GetContent() }},
		{"覆盖正文", 0, func() { requestContentSink = override.GetInput() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.read()
			var before, after runtime.MemStats
			var smallest = ^uint64(0)
			for range 3 {
				runtime.ReadMemStats(&before)
				tc.read()
				runtime.ReadMemStats(&after)
				smallest = min(smallest, after.TotalAlloc-before.TotalAlloc)
			}
			if smallest > tc.copies*requestAllocationPayload+requestAllocationPayload/2 {
				t.Errorf("读取 %d 字节产生 %d 字节分配，允许整份复制 %d 次", len(payload), smallest, tc.copies)
			}
		})
	}
	if len(requestAllSink["binary"].([]byte)) != len(payload) || !requestHasSink || requestContentSink != string(payload) {
		t.Fatal("参数快照、存在性或正文读取未返回预期结果")
	}
}

// 实际访问器分别覆盖只读查找、对外快照和原始/覆写正文，构造及流读取不计入预热后的测量。
func BenchmarkRequestReadOwnership(b *testing.B) {
	payload := bytes.Repeat([]byte{'z'}, requestAllocationPayload)
	raw := httptest.NewRequest(http.MethodPost, "/orders", bytes.NewReader(payload))
	req := MustNewRequest(raw).WithGet(map[string]any{"binary": payload})
	if _, err := req.Body(); err != nil {
		b.Fatal(err)
	}
	override := MustNewRequest(httptest.NewRequest(http.MethodPost, "/", nil)).WithInput(string(payload))
	for _, tc := range []struct {
		name string
		read func()
	}{
		{"all", func() { requestAllSink = req.All() }},
		{"has", func() { requestHasSink = req.Has("binary") }},
		{"raw_content", func() { requestContentSink = req.GetContent() }},
		{"input_content", func() { requestContentSink = override.GetInput() }},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				tc.read()
			}
		})
	}
}

// 单个字符串执行同一个已发布链；批量读取的下一项可以观察回调中安装的新链。
func TestRequestFilterReplacementDuringBulkRead(t *testing.T) {
	req := MustNewRequest(httptest.NewRequest(http.MethodPost, "/", nil))
	req.WithPost(map[string]any{"words": []string{"one", "two"}})
	old := []RequestFilter{
		func(value string) string {
			req.Filter(strings.ToUpper)
			return "[" + value
		}, nil, func(value string) string { return value + "]" },
	}
	published := req.Filter(old...)
	published[0], old[0] = nil, nil
	words := req.Only("words")["words"].([]string)
	if len(words) != 2 || words[0] != "[one]" || words[1] != "TWO" {
		t.Fatalf("回调中替换过滤链干扰了当前或下一项：%q", words)
	}
}

// 过滤列表已由请求拥有，逐叶处理的额外分配不应取决于是否注册了原样返回的过滤器。
func TestRequestFilterDoesNotAllocatePerString(t *testing.T) {
	req := MustNewRequest(httptest.NewRequest(http.MethodGet, "/", nil))
	req.Filter(func(value string) string { return value })
	allocs := testing.AllocsPerRun(30, func() { requestContentSink = req.FilterValue("订单") })
	if allocs != 0 {
		t.Fatalf("原样字符串过滤产生了 %.0f 次分配", allocs)
	}
}

func BenchmarkRequestBulkFilters(b *testing.B) {
	for _, size := range []int{1, 128, 1024} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			words := make([]string, size)
			for i := range words {
				words[i] = "订单"
			}
			req := MustNewRequest(httptest.NewRequest(http.MethodPost, "/", nil)).WithPost(map[string]any{"words": words})
			req.Filter(func(value string) string { return value })
			b.ReportAllocs()
			for b.Loop() {
				requestAllSink = req.All()
			}
		})
	}
}
