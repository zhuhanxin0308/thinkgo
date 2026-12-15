package context

import (
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
)

// ErrInvalidQuery 表示查询参数编码非法，不能使用被部分解析的参数。
var ErrInvalidQuery = errors.New("查询参数编码无效")

func (r *Request) queryValues() url.Values {
	values, _ := r.parsedQuery()
	return values
}

func (r *Request) parsedQuery() (url.Values, error) {
	if r == nil {
		return url.Values{}, nil
	}
	r.queryMu.Lock()
	defer r.queryMu.Unlock()
	text := ""
	if r.raw != nil && r.raw.URL != nil {
		text = r.raw.URL.RawQuery
	}
	if !r.querySet || r.queryText != text {
		r.queryCache, r.queryErr = url.ParseQuery(text)
		r.queryText, r.querySet = text, true
	}
	return r.queryCache, r.queryErr
}

func (r *Request) parsedMediaType() (string, error) {
	if r == nil {
		return "application/x-www-form-urlencoded", nil
	}
	text := r.headerValue("Content-Type")
	if text == "" {
		text = "application/x-www-form-urlencoded"
	}
	r.contentTypeMu.Lock()
	defer r.contentTypeMu.Unlock()
	if !r.contentTypeSet || r.contentTypeText != text {
		media, _, err := mime.ParseMediaType(text)
		r.mediaType, r.contentTypeErr = strings.ToLower(media), nil
		if err != nil {
			r.contentTypeErr = fmt.Errorf("%w: %v", ErrInvalidContentType, err)
		}
		r.contentTypeText, r.contentTypeSet = text, true
	}
	return r.mediaType, r.contentTypeErr
}

// parsedInputOverride 按输入与媒体类型缓存参数树，默认 Parse 与参数读取只构造一次。
func (r *Request) parsedInputOverride() (map[string]any, error, bool) {
	return r.inputOverrideState(true)
}

// inputOverrideState 将验证和参数树读取分开，同时在状态锁内保持输入版本一致。
func (r *Request) inputOverrideState(materialize bool) (map[string]any, error, bool) {
	state := r.peekThinkPHPState()
	if state == nil {
		return nil, nil, false
	}
	state.mu.RLock()
	overridden := state.inputSet
	state.mu.RUnlock()
	if !overridden {
		return nil, nil, false
	}
	media, mediaErr := r.parsedMediaType()
	state.mu.Lock()
	defer state.mu.Unlock()
	if mediaErr != nil {
		return nil, mediaErr, true
	}
	r.parseInputOverrideLocked(state, media, materialize)
	return state.inputValues, state.inputErr, true
}

// parseInputOverrideLocked 的调用方必须持有状态锁，保证校验与物化针对同一版本输入。
func (r *Request) parseInputOverrideLocked(state *requestThinkPHPState, media string, materialize bool) {
	if state.inputValue == "" && isJSONMediaType(media) && r.allowsAbsentJSON() {
		state.inputValues, state.inputErr = nil, nil
		return
	}
	if !state.inputParsed || state.inputMedia != media || state.inputLimit != r.maxBodyBytes {
		state.inputValues, state.inputErr = nil, nil
		switch {
		case int64(len(state.inputValue)) > r.maxBodyBytes:
			state.inputErr = fmt.Errorf("%w: 上限 %d 字节", ErrRequestBodyTooLarge, r.maxBodyBytes)
		case isJSONMediaType(media):
			if materialize {
				state.inputValues, state.inputErr = decodeStrictJSONObject([]byte(state.inputValue))
			} else {
				state.inputErr = validateStrictJSONDocument([]byte(state.inputValue), true)
			}
			if state.inputErr != nil {
				state.inputErr = fmt.Errorf("%w: %v", ErrInvalidJSONBody, state.inputErr)
			}
		case media == "application/x-www-form-urlencoded":
			state.inputValues, state.inputErr = parseFormInput(state.inputValue)
			if state.inputErr != nil {
				state.inputErr = fmt.Errorf("%w: %v", ErrInvalidFormBody, state.inputErr)
			}
		case media == "multipart/form-data":
			state.inputErr = fmt.Errorf("%w: multipart 输入必须通过原始请求流提供", ErrInvalidFormBody)
		}
		state.inputMedia, state.inputParsed, state.inputLimit = media, true, r.maxBodyBytes
	}
	if materialize && state.inputErr == nil && state.inputValues == nil && isJSONMediaType(media) {
		reader := strictJSONReader{body: []byte(state.inputValue), buildValues: true, keysValidated: true}
		value, err := reader.readValue(0)
		if err != nil {
			state.inputErr = fmt.Errorf("%w: %v", ErrInvalidJSONBody, err)
			return
		}
		state.inputValues = value.(map[string]interface{})
	}
}

// jsonInputOverride 在同一状态锁内取得已验证正文快照，防止并发替换输入时复用旧验证结论。
func (r *Request) jsonInputOverride() ([]byte, bool, bool, error) {
	state := r.peekThinkPHPState()
	if state == nil {
		return nil, false, false, nil
	}
	state.mu.RLock()
	overridden := state.inputSet
	tooLarge := int64(len(state.inputValue)) > r.maxBodyBytes
	state.mu.RUnlock()
	if !overridden {
		return nil, false, false, nil
	}
	if tooLarge {
		return nil, false, true, fmt.Errorf("%w: 上限 %d 字节", ErrRequestBodyTooLarge, r.maxBodyBytes)
	}
	media, mediaErr := r.parsedMediaType()
	state.mu.Lock()
	defer state.mu.Unlock()
	if mediaErr != nil {
		return nil, false, true, mediaErr
	}
	r.parseInputOverrideLocked(state, media, false)
	if state.inputErr != nil {
		return nil, false, true, state.inputErr
	}
	return []byte(state.inputValue), isJSONMediaType(media), true, nil
}

// RequestSources 保留来源、键存在性和多值的请求快照。调用方独占快照，可安全修改。
// 数据不经过兼容字符串过滤器，类型绑定和验证应处理原始输入。
type RequestSources struct {
	Query     url.Values
	Form      url.Values
	Header    http.Header
	Cookies   url.Values
	Body      map[string]any
	MediaType string
	HasBody   bool
}

// QueryValues 返回覆盖规则生效后的查询参数，严格报告原始查询字符串的编码错误。
func (r *Request) QueryValues() (url.Values, error) {
	if values, mayFormat := r.getOverrides(); values != nil {
		// 格式化集合可能调用用户实现的 String 方法，不能把已发布的原始集合交给它。
		if mayFormat {
			values = cloneRequestMap(values)
		}
		return sourceValues(values), nil
	}
	values, err := r.strictParsedQuery()
	if err != nil {
		return nil, err
	}
	return cloneSourceValues(values), nil
}

func (r *Request) strictParsedQuery() (url.Values, error) {
	values, err := r.parsedQuery()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidQuery, err)
	}
	return values, nil
}

// QueryKeys 返回严格查询解析后的独立键列表，顺序未定义。显式 WithGet 覆盖优先，
// 其中的自定义格式化与 QueryValues 相同，仍按完整覆盖集合执行。
func (r *Request) QueryKeys() ([]string, error) {
	values, plain, err := r.queryProjection()
	if err != nil {
		return nil, err
	}
	if plain != nil {
		return requestSourceKeys(plain), nil
	}
	return requestSourceKeys(values), nil
}

// QueryValuesFor 读取当前查询中单个键的全部值，使用与 QueryValues 相同的覆盖和严格解析规则。
// 返回切片归调用者所有，存在标志可区分缺失与空集合。
func (r *Request) QueryValuesFor(key string) ([]string, bool, error) {
	values, plain, err := r.queryProjection()
	if err != nil {
		return nil, false, err
	}
	if plain != nil {
		value, ok := plain[key]
		return sourceValueStrings(value), ok, nil
	}
	items, ok := values[key]
	return slices.Clone(items), ok, nil
}

// 每次读取当前发布版本。普通覆盖可按键取值；复杂覆盖须保留整次格式化的调用时点及隔离。
func (r *Request) queryProjection() (encoded url.Values, plain map[string]any, err error) {
	if values, mayFormat := r.getOverrides(); values != nil {
		if mayFormat {
			return sourceValues(cloneRequestMap(values)), nil, nil
		}
		return nil, values, nil
	}
	encoded, err = r.strictParsedQuery()
	return encoded, nil, err
}

func queryMayCallFormatter(values map[string]any) bool {
	for _, value := range values {
		if value == nil {
			continue
		}
		t := reflect.TypeOf(value)
		if t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
			// sourceValueStrings 逐项格式化集合，元素类型决定是否可能调用外部方法。
			t = t.Elem()
		}
		if t.PkgPath() != "" {
			return true
		}
		switch t.Kind() {
		case reflect.String, reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
			reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		default:
			// 接口、嵌套对象等可能有自定义格式化行为，沿用完整转换。
			return true
		}
	}
	return false
}

// Sources 在严格解析后创建统一快照，复用已经校验的 JSON 树，不重新读取或解码请求体。
func (r *Request) Sources() (RequestSources, error) {
	result, err := r.SourcesFor(SourceSelection{Query: true, Form: true, Header: true, Cookies: true, Body: true})
	return result.RequestSources, err
}

// SourcesFor 严格解析全部输入，但只复制所选来源；未选择的正文仍提供根键用于契约检查。
func (r *Request) SourcesFor(selection SourceSelection) (SelectedRequestSources, error) {
	var result SelectedRequestSources
	if r == nil || r.raw == nil {
		return result, errors.New("请求不能为空")
	}
	if err := r.Parse(); err != nil {
		return result, err
	}
	var fields SourceFields
	if selection.Fields != nil {
		fields = *selection.Fields
	}
	var err error
	result.Query, err = r.selectedQueryValues(selection.Query, fields.Query)
	if err != nil {
		return result, err
	}
	result.MediaType, err = r.parsedMediaType()
	if err != nil {
		return result, err
	}
	headers := r.raw.Header
	var postConfigured, inputConfigured bool
	if state := r.peekThinkPHPState(); state != nil {
		state.mu.RLock()
		postConfigured, inputConfigured = state.postSet, state.inputSet
		if state.headerSet {
			headers = state.headerValues
		}
		if selection.Cookies && state.cookieSet {
			result.Cookies = selectedSourceValues(state.cookieValues, fields.Cookies)
		}
		if inputConfigured {
			result.HasBody = len(state.inputValue) > 0
		}
		state.mu.RUnlock()
	}
	if selection.Header {
		if fields.Header == nil {
			result.Header = headers.Clone()
		} else {
			result.Header = selectedStrings(headers, fields.Header, http.CanonicalHeaderKey)
		}
	}
	if selection.Cookies && result.Cookies == nil {
		result.Cookies = selectedCookies(r.raw, fields.Cookies)
	}
	if !inputConfigured {
		// Parse 已完成缓存或流式表单解析；空正文的回放流不能被误判为有实体。
		result.HasBody = r.bodyCacheSize.Load() > 0 || errors.Is(r.originalBodyError(), ErrRequestBodyUnavailable)
	}
	formMedia := isFormMediaType(result.MediaType)
	copyValues := selection.Body
	if formMedia {
		copyValues = selection.Form
	}
	values, keys, overridden, err := r.selectedPostSnapshot(copyValues)
	if err != nil {
		return result, err
	}
	if overridden {
		if postConfigured {
			result.HasBody = true
		}
		if formMedia {
			if selection.Form {
				result.Form = sourceValues(values)
			} else {
				result.FormKeys = keys
			}
		} else {
			result.Body, result.BodyKeys = values, keys
		}
	} else if isJSONMediaType(result.MediaType) {
		if selection.Body {
			result.Body = cloneParsedObject(r.jsonBody)
		} else {
			result.BodyKeys = requestSourceKeys(r.jsonBody)
		}
	} else if formMedia {
		if selection.Form {
			result.Form = cloneSourceValues(r.raw.PostForm)
		} else {
			result.FormKeys = requestSourceKeys(r.raw.PostForm)
		}
	}
	return result, nil
}

func cloneSourceValues(values url.Values) url.Values {
	result := make(url.Values, len(values))
	for key, items := range values {
		result[key] = append([]string(nil), items...)
	}
	return result
}

// sourceValues 保留重复值和空集合，不将它们拼成一个字符串。
func sourceValues(values map[string]any) url.Values {
	result := make(url.Values, len(values))
	for key, value := range values {
		result[key] = sourceValueStrings(value)
	}
	return result
}

func sourceValueStrings(value any) []string {
	switch v := value.(type) {
	case nil:
		return nil
	case string:
		return []string{v}
	case []string:
		// 显式空切片仍表示存在的集合，与 nil 接口的来源值区别开。
		items := make([]string, len(v))
		copy(items, v)
		return items
	}
	reflected := reflect.ValueOf(value)
	if reflected.Kind() != reflect.Slice && reflected.Kind() != reflect.Array {
		return []string{fmt.Sprint(value)}
	}
	items := make([]string, reflected.Len())
	for index := range items {
		items[index] = fmt.Sprint(reflected.Index(index).Interface())
	}
	return items
}
