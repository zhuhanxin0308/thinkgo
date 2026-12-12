package middleware

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestTraceBrowserFailureRetainsDiagnostics 保证四种失败终态都保留有界浏览器诊断。
func TestTraceBrowserFailureRetainsDiagnostics(t *testing.T) {
	cases := []struct {
		name     string
		document string
		runErr   error
		ctxErr   error
		want     string
	}{
		{name: "进程失败", runErr: errors.New("browser exited"), ctxErr: context.DeadlineExceeded, want: "browser exited"},
		{name: "结果缺失", document: `<html><body>fixture</body></html>`, want: "未产生验收结果"},
		{name: "结果无效", document: `<pre id="trace-test-result">not-json</pre>`, want: "无法解析验收结果"},
		{name: "结果为空对象", document: `<pre id="trace-test-result">{}</pre>`, want: "缺少完整验收字段"},
		{name: "结果为null", document: `<pre id="trace-test-result">null</pre>`, want: "缺少完整验收字段"},
		{name: "字段为null", document: `<pre id="trace-test-result">{"failure":null,"violations":null}</pre>`, want: "缺少完整验收字段"},
		{name: "仅诊断字段", document: `<pre id="trace-test-result">{"diagnostics":{}}</pre>`, want: "缺少完整验收字段"},
		{name: "错误字段类型", document: `<pre id="trace-test-result">{"failure":false,"violations":[]}</pre>`, want: "无法解析验收结果"},
		{name: "语义失败", document: `<pre id="trace-test-result">{"failure":"console trace missing","violations":[]}</pre>`, want: "console trace missing"},
		{name: "安全策略失败", document: `<pre id="trace-test-result">{"failure":"","violations":["script-src"]}</pre>`, want: "script-src"},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			document := `<script id="tg-trace-data" type="application/json">{"private":"do-not-log-fixture-data"}</script>` + item.document
			err := traceBrowserRunError([]byte(document), []byte("browser-stderr-marker"), item.runErr, item.ctxErr)
			if err == nil || !strings.Contains(err.Error(), item.want) || !strings.Contains(err.Error(), "browser-stderr-marker") {
				t.Fatalf("失败原因或 stderr 丢失: %v", err)
			}
			if !strings.Contains(err.Error(), "data_present=true") || strings.Contains(err.Error(), "do-not-log-fixture-data") {
				t.Fatalf("DOM 摘要缺少节点状态或泄露调试值: %v", err)
			}
			if item.ctxErr != nil && !strings.Contains(err.Error(), item.ctxErr.Error()) {
				t.Fatalf("进程失败丢失上下文错误: %v", err)
			}
		})
	}
}

// TestTraceBrowserDiagnosticsAreBoundedAndRedacted 避免错误日志泄露 URL 凭据或放大输出。
func TestTraceBrowserDiagnosticsAreBoundedAndRedacted(t *testing.T) {
	const secretURL = "https://alice:secret@127.0.0.1/trace?token=hidden#fragment"
	diagnostic := secretURL + "\n" + strings.Repeat("x", 32*1024) + "\nlast-browser-error"
	err := traceBrowserRunError(nil, []byte(diagnostic), errors.New("browser failed: "+secretURL), nil)
	if err == nil {
		t.Fatal("进程失败必须返回错误")
	}
	message := err.Error()
	for _, secret := range []string{"alice", "secret", "hidden", "fragment", "token="} {
		if strings.Contains(message, secret) {
			t.Fatalf("诊断暴露 URL 敏感信息 %q", secret)
		}
	}
	if !strings.Contains(message, "last-browser-error") || len(message) > 8*1024 {
		t.Fatalf("诊断未保留尾部错误或输出越界: 字节数=%d", len(message))
	}
}

// TestTraceBrowserRedactsURLVariants 覆盖大小写协议及合法 URL 单引号，防止查询参数残留到诊断中。
func TestTraceBrowserRedactsURLVariants(t *testing.T) {
	for _, address := range []string{
		"HTTPS://alice:secret@127.0.0.1/console?token=hidden#fragment",
		"HtTp://alice:secret@127.0.0.1/html?token=hidden#fragment",
		"https://127.0.0.1/html?name=O'Connor&token=hidden#fragment",
		"HtTpS://alice:secret@127.0.0.1/console?name=O'Connor&token=hidden#fragment",
	} {
		for _, source := range []string{"错误原因", "标准错误输出"} {
			t.Run(source+"/"+address, func(t *testing.T) {
				var diagnostic []byte
				runErr := errors.New("browser failed")
				if source == "错误原因" {
					runErr = errors.New("browser failed: " + address)
				} else {
					diagnostic = []byte("resource failed: " + address)
				}
				err := traceBrowserRunError(nil, diagnostic, runErr, nil)
				if err == nil {
					t.Fatal("失败结果不应被隐藏")
				}
				for _, secret := range []string{"alice", "secret", "token=", "hidden", "fragment", "Connor"} {
					if strings.Contains(err.Error(), secret) {
						t.Fatalf("%s 诊断暴露 URL 信息 %q", source, secret)
					}
				}
				if !strings.Contains(err.Error(), "127.0.0.1/") {
					t.Fatal("脱敏丢失了用于定位本地资源的主机")
				}
			})
		}
	}
}

// TestTraceBrowserSuccessRequiresValidResult 验收成功不受浏览器非致命 stderr 影响。
func TestTraceBrowserSuccessRequiresValidResult(t *testing.T) {
	document := []byte(`<pre id="trace-test-result">{&quot;failure&quot;:&quot;&quot;,&quot;violations&quot;:[]}</pre>`)
	if err := traceBrowserRunError(document, []byte("non-fatal browser warning"), nil, nil); err != nil {
		t.Fatalf("合法验收结果被误判: %v", err)
	}
}
