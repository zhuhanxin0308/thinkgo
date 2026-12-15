package context

import (
	stdcontext "context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// TestRequestMetadataAccessors 验证请求元数据、绝对地址和兼容别名保持一致语义。
func TestRequestMetadataAccessors(t *testing.T) {
	requestContext := stdcontext.WithValue(stdcontext.Background(), struct{ name string }{"request"}, "context-value")
	raw := httptest.NewRequest(http.MethodGet, "https://example.com:8443/files/report.json?q=go", nil).WithContext(requestContext)
	raw.Header.Set("X-Requested-With", "XMLHttpRequest")
	raw.Header.Set("X-Empty", "")
	raw.AddCookie(&http.Cookie{Name: "sid", Value: "abc"})
	req := newRequestForTest(t, raw)

	if req.Method() != http.MethodGet || req.Host() != "example.com:8443" || req.Path() != "/files/report.json" {
		t.Fatalf("基础元数据错误: method=%q host=%q path=%q", req.Method(), req.Host(), req.Path())
	}
	if req.Pathinfo() != "files/report.json" || req.Ext() != "json" {
		t.Fatalf("路径别名或扩展名错误: pathinfo=%q ext=%q", req.Pathinfo(), req.Ext())
	}
	if req.Url() != "/files/report.json?q=go" || req.Url(true) != "https://example.com:8443/files/report.json?q=go" {
		t.Fatalf("URL 辅助结果错误: relative=%q complete=%q", req.Url(), req.Url(true))
	}
	if req.BaseUrl() != "/files/report.json" || req.BaseUrl(true) != "https://example.com:8443/files/report.json" || req.Root() != "" || req.Root(true) != "https://example.com:8443" {
		t.Fatalf("ThinkPHP URL 辅助结果错误: base=%q complete_base=%q root=%q complete_root=%q", req.BaseUrl(), req.BaseUrl(true), req.Root(), req.Root(true))
	}
	if !req.IsGet() || req.IsPost() || req.IsPut() || req.IsDelete() || !req.IsAjax() || !req.IsSsl() {
		t.Fatal("请求方法、AJAX 或 TLS 判断错误")
	}
	if req.Scheme() != "https" || req.Port() != 8443 || req.Cookie("sid") != "abc" || req.Cookie("missing") != "" {
		t.Fatalf("协议、端口或 Cookie 错误: scheme=%q port=%d", req.Scheme(), req.Port())
	}
	if req.Header("X-Empty", "fallback") != "" || req.Header("X-Missing", "fallback") != "fallback" {
		t.Fatal("请求头显式空值与缺失值语义错误")
	}
	if req.ContentType() != "" || req.Server("X-Requested-With") != "XMLHttpRequest" {
		t.Fatal("ContentType 默认值或 Server 兼容映射错误")
	}
	mediaType, err := req.MediaType()
	if err != nil || mediaType != "application/x-www-form-urlencoded" {
		t.Fatalf("媒体类型解析错误: type=%q err=%v", mediaType, err)
	}
	if req.Raw() != raw {
		t.Fatal("Raw 应返回当前原生请求")
	}
	if req.Context().Value(struct{ name string }{"request"}) != "context-value" {
		t.Fatal("Context 应返回原生请求上下文")
	}

	methods := map[string]func(*Request) bool{
		http.MethodPost:   (*Request).IsPost,
		http.MethodPut:    (*Request).IsPut,
		http.MethodDelete: (*Request).IsDelete,
	}
	for method, predicate := range methods {
		methodReq := newRequestForTest(t, httptest.NewRequest(method, "/", nil))
		if !predicate(methodReq) {
			t.Fatalf("方法判断 %s 应返回 true", method)
		}
	}
}

// TestRequestContextForNilRequest 验证空 Request 仍可安全获取后台上下文。
func TestRequestContextForNilRequest(t *testing.T) {
	var request *Request
	if request.Context() == nil {
		t.Fatal("空 Request.Context 不应返回 nil")
	}
	if _, ok := request.Context().Deadline(); ok {
		t.Fatal("后台上下文不应伪造截止时间")
	}
}

func TestRequestDomainWithoutPortPreservesIPv6Authority(t *testing.T) {
	req := newRequestForTest(t, httptest.NewRequest(http.MethodGet, "https://[2001:db8::1]:8443/files", nil))
	if req.Domain() != "https://[2001:db8::1]:8443" || req.Host(true) != "2001:db8::1" {
		t.Fatal("有端口域名与裸主机访问器不应改变")
	}
	for _, tc := range []struct {
		domain, want, hostname string
	}{
		{"", "https://[2001:db8::1]", "2001:db8::1"},
		{"http://[::1]:8080", "http://[::1]", "::1"},
		{"https://[::1]", "https://[::1]", "::1"},
		{"http://127.0.0.1:8080", "http://127.0.0.1", "127.0.0.1"},
		{"https://api.example.test:8443", "https://api.example.test", "api.example.test"},
	} {
		req.SetDomain(tc.domain)
		got := req.Domain(true)
		parsed, err := url.Parse(got)
		if err != nil || got != tc.want || parsed.Hostname() != tc.hostname || parsed.Port() != "" {
			t.Errorf("去除端口后应保留有效 URL authority，得到 %q，期望 %q，错误 %v", got, tc.want, err)
		}
	}
}

func TestRequestIntegerTextPreservesExactValueAcrossSources(t *testing.T) {
	large := int64(9007199254740993)
	raw := httptest.NewRequest(http.MethodPost, "/?query_id=9007199254740993.0", strings.NewReader(`{"body_id":9007199254740993e0}`))
	raw.Header.Set("Content-Type", "application/json")
	req := newRequestForTest(t, raw)
	req.SetRoute("route_id", "-9007199254740993.0")
	for key, want := range map[string]int64{"query_id": large, "body_id": large, "route_id": -large} {
		if got := req.ParamInt64(key, -1); got != want {
			t.Errorf("请求参数 %s 精度丢失，得到 %d，期望 %d", key, got, want)
		}
	}
	for _, tc := range []struct {
		text string
		want int64
	}{
		{"9007199254740993", large},
		{"9223372036854775807.0", math.MaxInt64},
		{"-9223372036854775808e0", math.MinInt64},
		{"1e2", 100},
		{"01_2", 12},
		{"012e0", 12},
		{"0x1.8p+2", 6},
		{"1.5", -1},
		{"0.999999999999999999999", -1},
		{"9223372036854775808.0", -1},
		{"-9223372036854775809e0", -1},
		{"1e-1000000", -1},
		{"1.0/1", -1},
	} {
		req.SetRoute("id", tc.text)
		if got := req.ParamInt64("id", -1); got != tc.want {
			t.Errorf("整数文本 %q 得到 %d，期望 %d", tc.text, got, tc.want)
		}
	}
	wantPlatform := 7
	if strconv.IntSize == 64 {
		wantPlatform = int(large)
	}
	if got := req.ParamInt("query_id", 7); got != wantPlatform {
		t.Errorf("平台 int 范围错误，得到 %d，期望 %d", got, wantPlatform)
	}
}

// TestRequestScalarConversions 验证所有受支持标量类型的格式化、整数、浮点和布尔转换边界。
func TestRequestScalarConversions(t *testing.T) {
	req := newRequestForTest(t, httptest.NewRequest(http.MethodGet, "/", nil))
	integerValues := map[string]struct {
		value    interface{}
		expected int64
	}{
		"int": {value: int(1), expected: 1}, "int8": {value: int8(2), expected: 2},
		"int16": {value: int16(3), expected: 3}, "int32": {value: int32(4), expected: 4},
		"int64": {value: int64(5), expected: 5}, "uint": {value: uint(6), expected: 6},
		"uint8": {value: uint8(7), expected: 7}, "uint16": {value: uint16(8), expected: 8},
		"uint32": {value: uint32(9), expected: 9}, "uint64": {value: uint64(10), expected: 10},
		"float32": {value: float32(11), expected: 11}, "float64": {value: float64(12), expected: 12},
		"number": {value: json.Number("1e2"), expected: 100}, "string": {value: "13", expected: 13},
	}
	for key, test := range integerValues {
		req.SetRoute(key, test.value)
		if got := req.ParamInt64(key, -1); got != test.expected {
			t.Fatalf("%s 转 int64 错误，期望 %d，实际 %d", key, test.expected, got)
		}
		if req.Param(key, "missing") == "missing" {
			t.Fatalf("%s 标量格式化不应回退默认值", key)
		}
	}
	req.SetRoute("too_large", uint64(math.MaxUint64))
	req.SetRoute("fraction", 1.5)
	if req.ParamInt64("too_large", 7) != 7 || req.ParamInt("fraction", 8) != 8 {
		t.Fatal("溢出或小数整数转换必须回退默认值")
	}
	if req.ParamFloat("number", -1) != 100 || req.ParamFloat("fraction", -1) != 1.5 {
		t.Fatal("有限浮点转换错误")
	}

	booleanValues := map[string]struct {
		value    interface{}
		expected bool
	}{
		"bool": {value: true, expected: true}, "one": {value: 1, expected: true},
		"zero": {value: float64(0), expected: false}, "yes": {value: "yes", expected: true},
		"off": {value: "OFF", expected: false},
	}
	for key, test := range booleanValues {
		req.SetRoute(key, test.value)
		if got := req.ParamBool(key, !test.expected); got != test.expected {
			t.Fatalf("%s 转 bool 错误，期望 %v，实际 %v", key, test.expected, got)
		}
	}
	if req.ParamBool("missing", true) != true || req.ParamFloat("missing", 2.5) != 2.5 {
		t.Fatal("缺失类型参数必须返回默认值")
	}
}

// TestRequestJSONArraysAndBinding 验证 JSON 数组标量化、严格绑定和嵌套快照。
func TestRequestJSONArraysAndBinding(t *testing.T) {
	body := `{"items":["a",2,true],"bad":[{"id":1}],"profile":{"name":"alice"}}`
	raw := httptest.NewRequest(http.MethodPost, "/json", strings.NewReader(body))
	raw.Header.Set("Content-Type", "application/problem+json")
	req := newRequestForTest(t, raw)
	if err := req.Parse(); err != nil {
		t.Fatalf("解析合法 +json 请求失败: %v", err)
	}
	if got := req.PostArray("items"); !reflect.DeepEqual(got, []string{"a", "2", "true"}) {
		t.Fatalf("JSON 标量数组转换错误: %#v", got)
	}
	if req.PostArray("bad") != nil || req.PostArray("missing") != nil {
		t.Fatal("复杂或缺失 JSON 数组应返回 nil")
	}
	var target struct {
		Items []interface{} `json:"items"`
	}
	if err := req.Json(&target); err != nil || len(target.Items) != 3 {
		t.Fatalf("严格 JSON 绑定失败: target=%#v err=%v", target, err)
	}
	if err := req.Json(nil); err == nil {
		t.Fatal("空 JSON 绑定目标必须返回错误")
	}
	if req.ParseError() != nil || req.JSONError() != nil {
		t.Fatalf("合法 JSON 不应保留解析错误: %v", req.ParseError())
	}
}

// TestRequestZeroValueAndNilRaw 验证零值 Request 与空原生请求不会 panic。
func TestRequestZeroValueAndNilRaw(t *testing.T) {
	var zero Request
	zero.Set("key", "value")
	zero.SetRoute("route", "value")
	if zero.GetData("key") != "value" || zero.Middleware("key") != "value" || zero.Input("key") != "" || zero.Input("route") != "value" {
		t.Fatal("零值 Request 的数据读写错误")
	}
	if zero.Method() != http.MethodGet || zero.Host() != "" || zero.Path() != "" || zero.Raw() != nil {
		t.Fatal("零值 Request 应使用 ThinkPHP 的 GET 默认方法，其它元数据为空")
	}
	if body, err := zero.Body(); err != nil || len(body) != 0 {
		t.Fatalf("零值 Request Body 应为空: body=%q err=%v", body, err)
	}
	if _, err := zero.File("file"); err == nil {
		t.Fatal("零值 Request 获取文件必须返回错误")
	}
	if err := zero.Cleanup(); err != nil {
		t.Fatalf("零值 Request 清理应幂等: %v", err)
	}
}

// TestPostArrayFollowsOverrides 数组读取与标量读取共享同一覆盖顺序，不能复活已删除的字段。
func TestPostArrayFollowsOverrides(t *testing.T) {
	req := newJSONValidationRequest(`{"tags":["old"]}`)
	defer req.Cleanup()
	req.Filter(strings.TrimSpace)
	check := func(want []string) {
		t.Helper()
		got := req.PostArray("tags")
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("PostArray 得到 %#v，期望 %#v", got, want)
		}
		if len(got) > 0 {
			got[0] = "changed"
			if !reflect.DeepEqual(req.PostArray("tags"), want) {
				t.Fatal("返回的切片污染请求")
			}
		}
	}
	check([]string{"old"})
	req.WithInput(`{"tags":[" new ",2,true]}`)
	check([]string{"new", "2", "true"})
	req.WithInput(`{"tags":[]}`)
	check([]string{})
	req.WithInput(`{}`)
	check(nil)
	req.WithPost(map[string]any{"tags": []string{" latest "}})
	check([]string{"latest"})
	req.WithPost(map[string]any{"tags": []any{map[string]string{"name": "nested"}}})
	check(nil)
	req.WithPost(map[string]any{})
	check(nil)
	form := MustNewRequest(httptest.NewRequest(http.MethodPost, "/", nil))
	defer form.Cleanup()
	form.WithPost(map[string]any{"tags": []string{"form"}})
	if form.PostArray("tags") != nil {
		t.Fatal("非 JSON 不能使用 PostArray")
	}
}
