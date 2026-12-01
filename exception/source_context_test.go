package exception

import (
	"bufio"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

type diagnosticReceiver struct{}

type diagnosticGeneric[T any] struct{}

func (*diagnosticReceiver) pointer(next func() string) string { return next() }
func (diagnosticReceiver) value(next func() string) string    { return next() }
func (*diagnosticGeneric[T]) generic() string                 { return captureDiagnosticStack() }
func captureDiagnosticStack() string                          { return string(debug.Stack()) }

func TestStackMetadataPreservesRuntimeFunctionNames(t *testing.T) {
	receiver := &diagnosticReceiver{}
	stack := receiver.pointer(func() string {
		return receiver.value((&diagnosticGeneric[int]{}).generic)
	})
	var names []string
	for _, frame := range parseGoStack(stack) {
		names = append(names, frame.Function)
	}
	joined := strings.Join(names, "\n")
	for _, part := range []string{
		".(*diagnosticReceiver).pointer", ".diagnosticReceiver.value", ".captureDiagnosticStack",
		".TestStackMetadataPreservesRuntimeFunctionNames.func1", ".(*diagnosticGeneric[", "]).generic",
	} {
		if !strings.Contains(joined, part) {
			t.Errorf("结构化运行时堆栈缺少 %q：%s", part, joined)
		}
	}
}

func TestStackMetadataOmitsSourceForJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "order.go")
	if err := os.WriteFile(path, []byte("package order\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	frames := parseGoStack("orders.validate()\n\t" + path + ":1 +0x20\n")
	if len(frames) != 1 || frames[0].Function != "orders.validate" || frames[0].ShortFile != "order.go" ||
		frames[0].Line != 1 || frames[0].Source != nil {
		t.Fatalf("JSON 所需的帧元数据错误或额外加载了源码：%#v", frames)
	}
}

func TestDebugRenderPreservesReceiverAndHTMLSource(t *testing.T) {
	handler := &Handle{App: &mockExceptionApp{debug: true}, TplDir: t.TempDir()}
	// 自定义模板只输出帧信息，避免测试被源码窗口中恰好出现的名称误导。
	const frameTemplate = "{{range .Frames}}{{.Function}}|{{if .Source}}有源码{{end}}\n{{end}}"
	if err := os.WriteFile(filepath.Join(handler.TplDir, "exception.html"), []byte(frameTemplate), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, media := range []string{"application/json", "text/html"} {
		t.Run(media, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "http://localhost/orders", nil)
			request.RemoteAddr = "127.0.0.1:12345"
			request.Header.Set("Accept", media)
			recorder := httptest.NewRecorder()
			var renderErr error
			(&diagnosticReceiver{}).pointer(func() string {
				renderErr = handler.Render(recorder, request, errors.New("订单异常"))
				return ""
			})
			if renderErr != nil || recorder.Code != http.StatusInternalServerError {
				t.Fatalf("渲染错误：%d, %v", recorder.Code, renderErr)
			}
			const name = ".(*diagnosticReceiver).pointer"
			if media == "text/html" {
				if !strings.Contains(recorder.Body.String(), name+"|有源码") {
					t.Errorf("HTML 缺少完整方法及源码：%s", recorder.Body.String())
				}
				return
			}
			var response struct{ Trace []string }
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil ||
				!strings.Contains(strings.Join(response.Trace, "\n"), name+" (source_context_test.go:") {
				t.Errorf("JSON 堆栈中的方法或位置错误：%v, %v", response.Trace, err)
			}
		})
	}
}

func TestSourceWindowSurvivesLongLines(t *testing.T) {
	const target = 20
	const radius = 8
	// 超长行含多字节字符，窗口截断后仍应提供合法 UTF-8 的可见提示。
	longLine := "//" + strings.Repeat("测", bufio.MaxScanTokenSize)
	for _, longAt := range []int{2, target, 22, 31} {
		t.Run(strconv.Itoa(longAt), func(t *testing.T) {
			lines := make([]string, 31)
			for i := range lines {
				lines[i] = "// line " + strconv.Itoa(i+1)
			}
			lines[longAt-1] = longLine
			path := filepath.Join(t.TempDir(), "order.go")
			if err := os.WriteFile(path, []byte(strings.Join(lines, "\r\n")), 0o600); err != nil {
				t.Fatal(err)
			}
			window := loadSourceContext(path, target, radius)
			if len(window) != 2*radius+1 {
				t.Fatalf("行 %d 之前或之后的源码缺失：窗口只有 %d 行", longAt, len(window))
			}
			for i, line := range window {
				n := target - radius + i
				if line.Number != n || line.IsCurrent != (n == target) || line.IsNear != (n >= target-2 && n <= target+2) {
					t.Errorf("源码定位错误：第 %d 行", n)
				}
				if n != longAt {
					if line.Content != lines[n-1] {
						t.Errorf("普通源码行 %d 的内容被改变", n)
					}
				} else if len(line.Content) >= len(longLine) || !utf8.ValidString(line.Content) || !strings.HasSuffix(line.Content, "…") {
					t.Errorf("超长行没有带提示的有界截断，长度=%d", len(line.Content))
				}
			}
		})
	}
	path := filepath.Join(t.TempDir(), "short.go")
	if lines := loadSourceContext(path, 1, radius); len(lines) != 0 {
		t.Fatal("不存在的文件返回了源码")
	}
	if err := os.WriteFile(path, []byte("first\r\nlast"), 0o600); err != nil {
		t.Fatal(err)
	}
	if lines := loadSourceContext(path, 2, radius); len(lines) != 2 || lines[1].Content != "last" || !lines[1].IsCurrent {
		t.Fatalf("没有换行符的最后一行错误：%v", lines)
	}
}

func BenchmarkDiagnosticStackSourceCost(b *testing.B) {
	path := filepath.Join(b.TempDir(), "order.go")
	if err := os.WriteFile(path, []byte(strings.Repeat("// order\n", 300)), 0o600); err != nil {
		b.Fatal(err)
	}
	var trace strings.Builder
	for _, line := range []int{200, 215, 230, 245, 260} {
		trace.WriteString("orders.(*Service).Validate()\n\t" + path + ":" + strconv.Itoa(line) + " +0x20\n")
	}
	stack := trace.String()
	for _, format := range []string{"JSON", "HTML"} {
		b.Run(format, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				frames := parseGoStack(stack)
				if format == "HTML" {
					for _, frame := range frames {
						loadSourceContext(frame.File, frame.Line, sourceWindowRadius)
					}
				}
			}
		})
	}
}

func TestSourceLinePreservesScannerBoundaries(t *testing.T) {
	prefix := strings.Repeat("x", maxSourceLineBytes)
	for _, test := range []struct{ name, raw, want string }{
		{"满缓冲且没有末尾换行", prefix, prefix},
		{"刚好达到显示上限且为 CRLF", prefix + "\r\n", prefix},
		{"超出显示上限一个字节", prefix + "a", prefix + "…"},
		{"末尾没有 LF 的 CR", "end\r", "end"},
		{"行内容以 CR 结尾", "end\r\r\n", "end\r"},
	} {
		t.Run(test.name, func(t *testing.T) {
			reader := bufio.NewReader(strings.NewReader(test.raw))
			got, err := readSourceLine(reader, true)
			if err != nil || got != test.want {
				t.Fatalf("行内容边界错误：读取长度 %d，期望 %d，错误 %v", len(got), len(test.want), err)
			}
		})
	}
}
