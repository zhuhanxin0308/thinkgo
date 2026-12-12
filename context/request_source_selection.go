package context

import (
	"net/http"
	"net/url"
	"slices"
)

// SourceSelection 指定需要复制值的来源；零值仅执行严格解析并收集正文根字段名。
// 未选择 Query 仍验证其编码，显式 WithGet 覆盖继续屏蔽原始查询字符串。
type SourceSelection struct {
	Query   bool
	Form    bool
	Header  bool
	Cookies bool
	Body    bool
	Fields  *SourceFields
}

// SourceFields 限定已选择来源的字段。nil 切片保留全部字段，空切片只校验来源。
// 请求头按 HTTP 规范拼写匹配，查询参数及 Cookie 名区分大小写。
type SourceFields struct {
	Query   []string
	Header  []string
	Cookies []string
}

// SelectedRequestSources 保存按需创建的独占快照，不与请求内部数据共享可变值。
// BodyKeys 和 FormKeys 仅在对应来源未被选择时提供，键顺序未定义且可由调用方排序。
type SelectedRequestSources struct {
	RequestSources
	BodyKeys []string
	FormKeys []string
}

func (r *Request) selectedQueryValues(selected bool, names []string) (url.Values, error) {
	if !selected {
		if values, _ := r.getOverrides(); values != nil {
			return nil, nil
		}
		_, err := r.strictParsedQuery()
		return nil, err
	}
	if names == nil {
		return r.QueryValues()
	}
	encoded, plain, err := r.queryProjection()
	if err != nil {
		return nil, err
	}
	if plain != nil {
		return selectedSourceValues(plain, names), nil
	}
	return selectedStrings(encoded, names, nil), nil
}

// selectedStrings 只复制声明字段的多值切片，保留空值及键的存在性。
func selectedStrings[T ~map[string][]string](values T, names []string, canonical func(string) string) T {
	result := make(T, min(len(names), len(values)))
	for _, name := range names {
		if canonical != nil {
			name = canonical(name)
		}
		if items, exists := values[name]; exists {
			result[name] = slices.Clone(items)
		}
	}
	return result
}

func selectedSourceValues(values map[string]any, names []string) url.Values {
	if names == nil {
		return sourceValues(values)
	}
	result := make(url.Values, min(len(names), len(values)))
	for _, name := range names {
		if value, exists := values[name]; exists {
			result[name] = sourceValueStrings(value)
		}
	}
	return result
}

func selectedCookies(raw *http.Request, names []string) url.Values {
	result := make(url.Values)
	if len(names) == 1 {
		// 单字段直接使用标准库筛选，保留重复同名值与整组 Cookie 上限校验。
		for _, cookie := range raw.CookiesNamed(names[0]) {
			result.Add(cookie.Name, cookie.Value)
		}
		return result
	}
	// 多字段仅解析一遍，避免按每个声明重复扫描全部 Cookie。
	var wanted map[string]bool
	if names != nil {
		if len(names) == 0 {
			return result
		}
		wanted = make(map[string]bool, len(names))
		for _, name := range names {
			wanted[name] = true
		}
	}
	for _, cookie := range raw.Cookies() {
		if wanted == nil || wanted[cookie.Name] {
			result.Add(cookie.Name, cookie.Value)
		}
	}
	return result
}

// 显式 POST 可包含任意类型，与解析器生成的参数树分开处理并保留覆盖输入的错误。
func (r *Request) selectedPostSnapshot(selected bool) (map[string]any, []string, bool, error) {
	state := r.peekThinkPHPState()
	if state == nil {
		return nil, nil, false, nil
	}
	state.mu.RLock()
	values, post := state.postValues, state.postSet
	state.mu.RUnlock()
	if post {
		if selected {
			return cloneRequestMap(values), nil, true, nil
		}
		return nil, requestSourceKeys(values), true, nil
	}
	values, err, overridden := r.parsedInputOverride()
	// 首次 Parse 之后仍可能发生 WithInput，必须传播当前版本的错误，不能发布空值或空键快照。
	if err != nil {
		return nil, nil, overridden, err
	}
	if !overridden {
		return nil, nil, false, nil
	}
	if selected {
		return cloneParsedObject(values), nil, true, nil
	}
	return nil, requestSourceKeys(values), true, nil
}

func requestSourceKeys[T any](values map[string]T) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return keys
}
