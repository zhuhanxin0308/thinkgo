// Package configjson 为配置文件、环境覆盖和缓存生成提供一致的 JSON 读取规则。
package configjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/snapshot"
)

// MaxFileBytes 是源配置文件及生成缓存共同的字节上限。
const MaxFileBytes int64 = 8 * 1024 * 1024

var (
	ErrFileTooLarge = errors.New("config file is too large")
	ErrDuplicateKey = errors.New("duplicate config key")
	ErrTooDeep      = errors.New("config JSON is too deep")
)

// ReadFile 使用文件预算并返回键已规范化的配置对象。
func ReadFile(content []byte) (map[string]any, error) {
	if int64(len(content)) > MaxFileBytes {
		return nil, ErrFileTooLarge
	}
	value, err := read(bytes.NewReader(content), true)
	if err != nil {
		return nil, err
	}
	object, ok := value.(map[string]any)
	if !ok {
		if value != nil {
			// 保留标准库针对数组和标量根节点返回的类型错误。
			return nil, json.Unmarshal(content, &object)
		}
		return nil, errors.New("config JSON root must be an object")
	}
	return object, nil
}

// ReadValue 读取单一 JSON 值，保留原始成员名，供目标 Go 类型决定字段匹配。
func ReadValue(source io.Reader) (any, error) {
	return read(source, false)
}

func read(source io.Reader, canonical bool) (any, error) {
	decoder := json.NewDecoder(source)
	decoder.UseNumber()
	value, err := readValue(decoder, canonical, 0, "$")
	if err != nil {
		return nil, err
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			err = errors.New("config JSON contains trailing data")
		}
		return nil, err
	}
	return value, nil
}

func readValue(decoder *json.Decoder, canonical bool, depth int, path string) (any, error) {
	if depth > snapshot.MaxDepth {
		return nil, fmt.Errorf("%w at %s", ErrTooDeep, path)
	}
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		object := make(map[string]any)
		seen := make(map[string]struct{})
		for decoder.More() {
			member, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			key := member.(string)
			lower := strings.ToLower(key)
			if _, duplicate := seen[lower]; duplicate {
				return nil, fmt.Errorf("%w at %s.%s", ErrDuplicateKey, path, key)
			}
			seen[lower] = struct{}{}
			child, err := readValue(decoder, canonical, depth+1, path+"."+key)
			if err != nil {
				return nil, err
			}
			if canonical {
				key = lower
			}
			object[key] = child
		}
		_, err := decoder.Token()
		return object, err
	case json.Delim('['):
		array := make([]any, 0)
		for decoder.More() {
			child, err := readValue(decoder, canonical, depth+1, fmt.Sprintf("%s[%d]", path, len(array)))
			if err != nil {
				return nil, err
			}
			array = append(array, child)
		}
		_, err := decoder.Token()
		return array, err
	default:
		return token, nil
	}
}
