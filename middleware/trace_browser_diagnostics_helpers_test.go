package middleware

import (
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strings"

	htmlparser "golang.org/x/net/html"
)

const traceBrowserDiagnosticLimit = 4096

var traceBrowserDiagnosticURL = regexp.MustCompile(`(?i:https?)://[^\s<>"]+`)

// traceBrowserRunError 统一处理进程与页面验收终态，失败时只附加无调试值的 DOM 摘要。
func traceBrowserRunError(document, diagnostic []byte, runErr, ctxErr error) error {
	failure := func(reason string) error {
		return fmt.Errorf("%s\nDOM: %s\n浏览器 stderr: %s", traceBrowserClip(traceBrowserRedact(reason)),
			traceBrowserDOMSummary(document), traceBrowserClip(traceBrowserRedact(string(diagnostic))))
	}
	if runErr != nil {
		return failure(fmt.Sprintf("浏览器执行失败: %v；上下文错误: %v", runErr, ctxErr))
	}
	_, result, found := strings.Cut(string(document), `<pre id="trace-test-result">`)
	result, _, ended := strings.Cut(result, "</pre>")
	if !found || !ended {
		return failure("浏览器未产生验收结果")
	}
	var report struct {
		Failure     *string         `json:"failure"`
		Violations  *[]string       `json:"violations"`
		Diagnostics json.RawMessage `json:"diagnostics"`
	}
	if err := json.Unmarshal([]byte(html.UnescapeString(result)), &report); err != nil {
		return failure(fmt.Sprintf("无法解析验收结果: %v", err))
	}
	if report.Failure == nil || report.Violations == nil {
		return failure("浏览器缺少完整验收字段")
	}
	if *report.Failure != "" || len(*report.Violations) != 0 {
		return failure(fmt.Sprintf("默认 CSP 浏览器验收失败: failure=%q violations=%v diagnostics=%s",
			*report.Failure, *report.Violations, traceBrowserRedact(string(report.Diagnostics))))
	}
	return nil
}

// traceBrowserDOMSummary 仅描述测试节点与资产状态，不输出页面文本、属性值或 JSON 正文。
func traceBrowserDOMSummary(document []byte) string {
	tokenizer := htmlparser.NewTokenizer(strings.NewReader(string(document)))
	var dataPresent, dataValid, traceScript, fixtureScript, resultPresent, inData bool
	dataBytes := 0
	for {
		switch tokenizer.Next() {
		case htmlparser.ErrorToken:
			return fmt.Sprintf("data_present=%t data_bytes=%d data_valid=%t trace_script=%t fixture_script=%t result_present=%t",
				dataPresent, dataBytes, dataValid, traceScript, fixtureScript, resultPresent)
		case htmlparser.StartTagToken:
			token := tokenizer.Token()
			for _, attribute := range token.Attr {
				if attribute.Key == "id" && attribute.Val == "trace-test-result" {
					resultPresent = true
				}
				if token.Data != "script" {
					continue
				}
				if attribute.Key == "id" && attribute.Val == "tg-trace-data" {
					dataPresent, inData = true, true
				}
				if attribute.Key == "src" {
					traceScript = traceScript || attribute.Val == traceScriptPath
					fixtureScript = fixtureScript || attribute.Val == "/trace-csp-test.js"
				}
			}
		case htmlparser.TextToken:
			if inData {
				text := tokenizer.Text()
				dataBytes += len(text)
				dataValid = json.Valid(text)
			}
		case htmlparser.EndTagToken:
			name, _ := tokenizer.TagName()
			if string(name) == "script" {
				inData = false
			}
		}
	}
}

// traceBrowserRedact 只保留测试资源路径，删除浏览器 URL 中的凭据、参数和片段。
func traceBrowserRedact(value string) string {
	return traceBrowserDiagnosticURL.ReplaceAllStringFunc(value, func(raw string) string {
		parsed, err := url.Parse(raw)
		if err != nil {
			return "[浏览器 URL]"
		}
		parsed.User, parsed.RawQuery, parsed.Fragment = nil, "", ""
		parsed.RawPath = ""
		switch parsed.Path {
		case "/html", "/console", "/trace-csp-test.js", traceScriptPath, traceStylesheetPath:
		default:
			parsed.Path = "/[已隐藏路径]"
		}
		return parsed.String()
	})
}

// traceBrowserClip 同时保留诊断开头与末尾，避免无界输出且不丢失最终错误。
func traceBrowserClip(value string) string {
	if len(value) <= traceBrowserDiagnosticLimit {
		return value
	}
	const marker = "\n[诊断已截断]\n"
	remaining := traceBrowserDiagnosticLimit - len(marker)
	return value[:remaining/2] + marker + value[len(value)-(remaining-remaining/2):]
}
