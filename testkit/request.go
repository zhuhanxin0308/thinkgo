package testkit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
)

const (
	testRemoteAddr = "192.0.2.1:1234"
)

// Do 保留调用方请求的上下文、请求头与 Cookie，在内存中记录真实内核响应。
func (host *Host) Do(request *http.Request) (*httptest.ResponseRecorder, error) {
	if host == nil || host.handler == nil || request == nil {
		return nil, errors.New("测试宿主或请求为空")
	}
	if err := request.Context().Err(); err != nil {
		return nil, err
	}
	response := httptest.NewRecorder()
	host.ServeHTTP(response, request)
	return response, nil
}

// JSON 编码请求数据并发送 JSON 请求；需要自定义上下文或请求头时使用 Do。
// body 为 nil 时不发送请求体，可用于无请求体的 GET 和 DELETE。
func (host *Host) JSON(method, target string, body any) (*httptest.ResponseRecorder, error) {
	var reader io.Reader
	if body != nil {
		content, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(content)
	}
	request, err := newInboundTestRequest(method, target, reader)
	if err != nil {
		return nil, err
	}
	request.RemoteAddr = testRemoteAddr
	request.Header.Set("Accept", "application/json")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	return host.Do(request)
}

// newInboundTestRequest 保留返回错误的合同，同时由标准测试工具建立 TLS 与原始请求目标。
func newInboundTestRequest(method, target string, body io.Reader) (request *http.Request, err error) {
	// 先沿用原有语法检查，避免将目标中的控制字符解释为测试请求行或请求头。
	validated, err := http.NewRequest(method, target, nil)
	if err != nil {
		return nil, err
	}
	// httptest 对非法入站目标使用 panic；仅在这个标准构造边界适配成已有的 error 返回。
	defer func() {
		if recovered := recover(); recovered != nil {
			request = nil
			err = fmt.Errorf("测试请求参数无效: %v", recovered)
		}
	}()
	inboundTarget := target
	if validated.URL.Scheme == "https" {
		// URL 解析已将协议名转为小写；只规范化协议名，保留路径与查询原始字节。
		inboundTarget = validated.URL.Scheme + target[len(validated.URL.Scheme):]
	}
	request = httptest.NewRequest(method, inboundTarget, body)
	request.RequestURI = target
	return request, nil
}

// DecodeJSON 校验媒体类型并解码单个 JSON 值，不消耗记录器原有响应体。
// 动态数字使用 json.Number，避免游标与大整数在测试断言前丢失精度。
func DecodeJSON[T any](response *httptest.ResponseRecorder) (T, error) {
	var value T
	if response == nil {
		return value, errors.New("测试响应为空")
	}
	// Result 返回响应首次提交时的头部快照；关闭其独立 Body，解码仍使用 Recorder 原始缓冲区。
	result := response.Result()
	defer result.Body.Close()
	contentType := result.Header.Get("Content-Type")
	media, _, err := mime.ParseMediaType(contentType)
	if err != nil || media != "application/json" && !strings.HasSuffix(media, "+json") {
		return value, fmt.Errorf("测试响应不是 JSON: %q", contentType)
	}
	// 标准记录器允许关闭正文缓冲区，此时与普通空正文保持相同的错误合同。
	if response.Body == nil {
		return value, io.EOF
	}
	decoder := json.NewDecoder(bytes.NewReader(response.Body.Bytes()))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		var zero T
		return zero, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		var zero T
		return zero, errors.New("测试响应包含多余 JSON 数据")
	}
	return value, nil
}
