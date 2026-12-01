package middleware

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/debug"
)

var traceConsoleMarshalCalls atomic.Int64

type traceConsoleMarshalProbe int

func (value traceConsoleMarshalProbe) MarshalJSON() ([]byte, error) {
	traceConsoleMarshalCalls.Add(1)
	return []byte(strconv.Itoa(int(value))), nil
}

type traceConsoleOnceProbe int

func (traceConsoleOnceProbe) MarshalJSON() ([]byte, error) {
	if traceConsoleMarshalCalls.Add(1) > 1 {
		return nil, fmt.Errorf("诊断值只能编码一次")
	}
	return []byte(`"healthy-first-value"`), nil
}

// TestTraceConsoleDoesNotRetryHealthyValues 错误变量不能导致先前成功的业务编码器重复执行。
func TestTraceConsoleDoesNotRetryHealthyValues(t *testing.T) {
	traceConsoleMarshalCalls.Store(0)
	info := map[string]interface{}{"vars": map[string]interface{}{
		"a-healthy": traceConsoleOnceProbe(1),
		"z-invalid": math.NaN(),
	}}
	vars := traceConsolePayload(t, buildConsoleTrace(info))["vars"].(map[string]interface{})
	if count := traceConsoleMarshalCalls.Load(); count != 1 || vars["a-healthy"] != "healthy-first-value" {
		t.Fatalf("错误变量触发重复编码或破坏健康值: 次数=%d 变量=%v", count, vars)
	}
}

// TestTraceConsoleOnlyRendersSelectedFormat 防止 Console 请求执行最终不会使用的 HTML 变量渲染。
func TestTraceConsoleOnlyRendersSelectedFormat(t *testing.T) {
	traceConsoleMarshalCalls.Store(0)
	trace := &Trace{Debug: &debug.Debug{Enabled: true}, Type: "console"}
	response := trace.Handle(newLocalTraceRequest(http.MethodGet, "http://example.com/page"), func(request *fwcontext.Request) *fwcontext.Response {
		debug.FromRequest(request).AddVar("probe", traceConsoleMarshalProbe(7))
		return fwcontext.NewResponse().ContentType("text/html", "utf-8").Content("<body>fixture</body>")
	})
	if count := traceConsoleMarshalCalls.Load(); count != 1 {
		t.Fatalf("同一变量被渲染 %d 次，Console 只应生成一种表示", count)
	}
	if body := string(response.GetBody()); strings.Contains(body, "tg-debug-bar") || !strings.Contains(body, "tg-trace-data") {
		t.Fatalf("输出模式错误: %s", body)
	}
}

// TestTraceConsolePreservesHealthyDiagnostics 错误变量只能影响自身，不能吞掉其余请求诊断。
func TestTraceConsolePreservesHealthyDiagnostics(t *testing.T) {
	for name, invalid := range map[string]interface{}{
		"NaN": math.NaN(), "正无穷": math.Inf(1), "负无穷": math.Inf(-1),
		"复数": complex(2, 3), "嵌套字段": map[string]interface{}{"metric": math.NaN()},
		"超范围日期": time.Date(10000, time.January, 1, 0, 0, 0, 0, time.UTC),
	} {
		t.Run(name, func(t *testing.T) {
			trace := &Trace{Debug: &debug.Debug{Enabled: true}, Type: "console"}
			response := trace.Handle(newLocalTraceRequest(http.MethodGet, "http://example.com/page"), func(request *fwcontext.Request) *fwcontext.Response {
				collector := debug.FromRequest(request)
				collector.AddLog("info", "healthy-log")
				collector.AddSql("SELECT 1", time.Millisecond)
				collector.AddCache("GET", "healthy-cache")
				collector.AddFile("healthy-file")
				collector.AddVar("ready", true)
				collector.AddVar("invalid", invalid)
				return fwcontext.NewResponse().ContentType("text/html", "utf-8").Content("<body>fixture</body>")
			})
			payload := traceConsolePayload(t, string(response.GetBody()))
			for _, key := range []string{"logs", "sqls", "cache", "files", "req_method"} {
				if _, exists := payload[key]; !exists {
					t.Errorf("正常诊断字段 %s 丢失: %v", key, payload)
				}
			}
			vars, ok := payload["vars"].(map[string]interface{})
			if !ok || vars["ready"] != true {
				t.Fatalf("正常变量丢失: %v", payload)
			}
			if note, ok := vars["invalid"].(string); !ok || !strings.Contains(note, "JSON") {
				t.Fatalf("错误变量缺少明确标记: %v", vars["invalid"])
			}
		})
	}
}

// TestTraceConsolePreservesUnsafeIntegers 让浏览器以十进制字符串接收超安全范围整数。
func TestTraceConsolePreservesUnsafeIntegers(t *testing.T) {
	info := map[string]interface{}{
		"vars": map[string]interface{}{
			"safe": int64(1<<53 - 1), "negativeSafe": -int64(1<<53 - 1),
			"boundary": int64(1 << 53), "id": int64(1<<53 + 1), "negative": -int64(1<<53 + 1),
			"maxSigned": int64(math.MaxInt64), "maxUnsigned": uint64(math.MaxUint64),
			"nested": []interface{}{uint64(math.MaxUint64), map[string]interface{}{"id": int64(1<<53 + 1)}},
			"text":   `"9007199254740993"\escaped`, "finite": 0.75,
		},
	}
	vars := traceConsolePayload(t, buildConsoleTrace(info))["vars"].(map[string]interface{})
	for key, want := range map[string]string{
		"boundary": "9007199254740992", "id": "9007199254740993", "negative": "-9007199254740993",
		"maxSigned": "9223372036854775807", "maxUnsigned": "18446744073709551615",
	} {
		if vars[key] != want {
			t.Errorf("%s 无损表示错误: got=%v (%T), want=%s", key, vars[key], vars[key], want)
		}
	}
	if vars["safe"] != float64(1<<53-1) || vars["negativeSafe"] != -float64(1<<53-1) || vars["finite"] != 0.75 || vars["text"] != info["vars"].(map[string]interface{})["text"] {
		t.Fatalf("正常数字或字符串合同改变: %v", vars)
	}
	nested := vars["nested"].([]interface{})
	if nested[0] != "18446744073709551615" || nested[1].(map[string]interface{})["id"] != "9007199254740993" {
		t.Fatalf("嵌套整数失真: %v", nested)
	}
	if _, ok := info["vars"].(map[string]interface{})["id"].(int64); !ok {
		t.Fatal("Console 表示修改了原始快照类型")
	}
}

// FuzzConsoleIntegerRepresentation 用标准 JSON 解码器与任意精度整数验证 token 改写的语义。
func FuzzConsoleIntegerRepresentation(f *testing.F) {
	for _, seed := range []string{
		`{"id":9007199254740993,"nested":[-9223372036854775808,"9007199254740993"]}`,
		`{"quoted":"\\\"9007199254740993","decimal":9007199254740993.25,"exponent":1e+20}`,
		`[null,true,0,-0,9007199254740991,9007199254740992,18446744073709551615]`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, encoded []byte) {
		const maxFuzzJSONBytes = 4 << 10
		if len(encoded) > maxFuzzJSONBytes || !json.Valid(encoded) {
			t.Skip()
		}
		decode := func(data []byte) interface{} {
			decoder := json.NewDecoder(strings.NewReader(string(data)))
			decoder.UseNumber()
			var value interface{}
			if err := decoder.Decode(&value); err != nil {
				t.Fatalf("合法输入在改写后损坏: %v", err)
			}
			return value
		}
		var expected func(interface{}) interface{}
		expected = func(value interface{}) interface{} {
			switch typed := value.(type) {
			case json.Number:
				integer, ok := new(big.Int).SetString(string(typed), 10)
				if ok && new(big.Int).Abs(integer).Cmp(big.NewInt(1<<53-1)) > 0 {
					return string(typed)
				}
			case []interface{}:
				for index := range typed {
					typed[index] = expected(typed[index])
				}
			case map[string]interface{}:
				for key := range typed {
					typed[key] = expected(typed[key])
				}
			}
			return value
		}
		if got, want := decode(quoteConsoleUnsafeIntegers(encoded)), expected(decode(encoded)); !reflect.DeepEqual(got, want) {
			t.Fatalf("整数改写改变了其他 JSON 值: got=%#v want=%#v", got, want)
		}
	})
}

func traceConsolePayload(t *testing.T, body string) map[string]interface{} {
	t.Helper()
	_, encoded, found := strings.Cut(body, `<script type="application/json" id="tg-trace-data">`)
	encoded, _, closed := strings.Cut(encoded, "</script>")
	if !found || !closed {
		t.Fatalf("缺少 Console 数据块: %s", body)
	}
	var decoded map[string]interface{}
	if err := json.Unmarshal([]byte(encoded), &decoded); err != nil {
		t.Fatalf("Console 数据不是合法 JSON: %v", err)
	}
	return decoded
}

// BenchmarkTraceConsoleDiagnostics 覆盖空、常见与达到日志上限的实际中间件路径。
func BenchmarkTraceConsoleDiagnostics(b *testing.B) {
	for _, count := range []int{0, 20, debug.MaxLogEntries} {
		b.Run(strconv.Itoa(count), func(b *testing.B) {
			trace := &Trace{Debug: &debug.Debug{Enabled: true}, Type: "console"}
			b.ReportAllocs()
			for b.Loop() {
				traceAllocationResponseSink = trace.Handle(newLocalTraceRequest(http.MethodGet, "http://example.com/page"), func(request *fwcontext.Request) *fwcontext.Response {
					collector := debug.FromRequest(request)
					for range count {
						collector.AddLog("info", "business operation completed")
					}
					collector.AddSql("SELECT 1", time.Millisecond)
					collector.AddCache("GET", "business-key")
					collector.AddVar("ready", true)
					return fwcontext.NewResponse().ContentType("text/html", "utf-8").Content("<body>fixture</body>")
				})
			}
		})
	}
}
