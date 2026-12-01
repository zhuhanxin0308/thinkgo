package context

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

type requestFormattingMap map[string]string

func (value requestFormattingMap) String() string {
	previous := value["text"]
	value["text"] = "外部格式化改写"
	return previous
}

// QueryValues 要调用外部格式化器，格式化器接触到的可变集合必须与请求持有的集合隔离。
func TestQueryValuesFormatsIndependentCollections(t *testing.T) {
	req := MustNewRequest(httptest.NewRequest(http.MethodGet, "/", nil)).
		WithGet(map[string]any{"payload": requestFormattingMap{"text": "初始"}})
	for range 2 {
		query, err := req.QueryValues()
		if err != nil || query.Get("payload") != "初始" {
			t.Fatalf("查询值格式化回写了请求数据：%v, %v", query, err)
		}
	}
}

// 普通容器与强类型容器共享输入集合时，只有通过普通过滤边界的字符串应该改变。
func TestRequestMergedParametersPreserveFilterBoundaries(t *testing.T) {
	type typedMap map[string][]string
	shared := []string{" padded "}
	var absent []byte
	empty := []byte{}
	tree := map[string]any{"words": shared, "typed": typedMap{"words": shared}, "nil": absent, "empty": empty}
	tree["self"] = tree
	request := MustNewRequest(httptest.NewRequest(http.MethodPost, "/", nil)).
		WithRoute(map[string]any{"winner": "route"}).WithGet(map[string]any{"winner": "query"}).
		WithPost(map[string]any{"winner": "body", "tree": tree})
	request.Filter(strings.TrimSpace)
	values := request.All()
	graph := values["tree"].(map[string]any)
	if values["winner"] != "body" || graph["nil"].([]byte) != nil || graph["empty"].([]byte) == nil ||
		!slices.Equal(graph["words"].([]string), []string{"padded"}) || graph["typed"].(typedMap)["words"][0] != " padded " {
		t.Fatal("合并来源、空集合或强类型边界的语义发生变化")
	}
	graph["self"].(map[string]any)["added"] = true
	graph["words"].([]string)[0] = "改写"
	if graph["added"] != true || graph["typed"].(typedMap)["words"][0] != " padded " || shared[0] != " padded " {
		t.Fatal("循环引用或过滤边界的集合所有权发生变化")
	}
	if next := request.Except("winner")["tree"].(map[string]any); next["added"] != nil || next["words"].([]string)[0] != "padded" {
		t.Fatal("公开结果的更改污染了后续快照")
	}
}

func TestRequestBorrowedContentKeepsBodyErrorsAndIsolation(t *testing.T) {
	var nilRequest *Request
	if nilRequest.GetContent() != "" {
		t.Fatal("空请求必须返回空正文")
	}
	const binary = "\xff\x00ok"
	req := MustNewRequest(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(binary)), WithMaxBodyBytes(int64(len(binary))))
	var readers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			if req.GetInput() != binary {
				t.Error("并发首次读取改变了二进制正文")
			}
		})
	}
	readers.Wait()
	body, err := req.Body()
	if err != nil || len(body) != len(binary) {
		t.Fatalf("原始正文快照错误：%q, %v", body, err)
	}
	body[0] = 'x'
	if req.GetContent() != binary {
		t.Fatal("可变字节快照污染了原始文本")
	}
	req.WithInput(binary + "x")
	if req.GetContent() != "" || !errors.Is(req.BodyReadError(), ErrRequestBodyTooLarge) {
		t.Fatal("覆盖文本绕过正文长度上限")
	}
	req.WithInput("")
	if req.GetInput() != "" || req.BodyReadError() != nil {
		t.Fatal("显式空正文没有替换旧输入和超限状态")
	}
	failure := errors.New("读取器失败")
	for _, source := range []*replacementBodyProbe{
		{Reader: failingBodyReader{err: failure}}, {Reader: strings.NewReader("data"), closeErr: failure},
	} {
		request := MustNewRequest(httptest.NewRequest(http.MethodPost, "/", source))
		if request.GetContent() != "" || !errors.Is(request.BodyReadError(), failure) {
			t.Fatalf("读取或关闭错误被文本访问器吞掉：%v", request.BodyReadError())
		}
	}
	raw := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("--part--\r\n"))
	raw.Header.Set("Content-Type", "multipart/form-data; boundary=part")
	form := MustNewRequest(raw)
	if err := form.Parse(); err != nil {
		t.Fatal(err)
	}
	if form.GetInput() != "" || !errors.Is(form.BodyReadError(), ErrRequestBodyUnavailable) {
		t.Fatalf("已消费的 multipart 正文没有保留状态：%v", form.BodyReadError())
	}
}

// 存在性不格式化值；显式空值、解析失败回退及各来源的优先级在只读路径上保持一致。
func TestRequestHasAcrossParameterSources(t *testing.T) {
	raw := httptest.NewRequest(http.MethodPost, "/?twice=a&twice=b", strings.NewReader(`{"empty":null}`))
	raw.Header.Set("Content-Type", "application/json")
	req := MustNewRequest(raw).WithRoute(map[string]any{"route": ""})
	if !req.Has("empty") || !req.Has("twice") || !req.Has("route") || req.Has("missing") {
		t.Fatal("JSON null、重复查询、空路由或缺失字段的判定错误")
	}
	req.WithInput("{")
	if req.Has("empty") || !req.Has("twice") || !req.Has("route") {
		t.Fatal("无效输入不应隐藏其他来源")
	}
	req.WithHeader(map[string]string{"Content-Type": "application/x-www-form-urlencoded"}).WithInput("form=&repeat=x&repeat=y")
	if !req.Has("form") || !req.Has("repeat") || req.Has("empty") {
		t.Fatal("覆盖表单的空值和多值存在性错误")
	}
	req.WithGet(map[string]any{"onlyGet": nil}).WithPost(map[string]any{"onlyPost": []byte{}})
	if !req.Has("onlyGet") || !req.Has("onlyPost") || !req.Has("route") || req.Has("form") || req.Has("twice") {
		t.Fatal("显式 GET/POST 覆盖没有替换对应来源")
	}
}
