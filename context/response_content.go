package context

import (
	"fmt"
	"reflect"
	"strconv"
)

// responseContentBytes 仅复制一次已有字节，其他输入保持原有标量和 Stringer 合同。
func responseContentBytes(content interface{}) ([]byte, error) {
	if source, ok := content.([]byte); ok {
		body := make([]byte, len(source))
		copy(body, source)
		return body, nil
	}
	text, err := responseContentString(content)
	if err != nil {
		return nil, err
	}
	return []byte(text), nil
}

func responseContentString(content interface{}) (text string, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			text = ""
			err = fmt.Errorf("%w: 内容字符串化失败", ErrResponseSerialization)
		}
	}()
	if content == nil {
		return "", nil
	}
	if stringer, ok := content.(fmt.Stringer); ok {
		return stringer.String(), nil
	}
	value := reflect.ValueOf(content)
	switch value.Kind() {
	case reflect.String:
		return value.String(), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(value.Int(), 10), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return strconv.FormatUint(value.Uint(), 10), nil
	case reflect.Float32:
		return strconv.FormatFloat(value.Float(), 'g', -1, 32), nil
	case reflect.Float64:
		return strconv.FormatFloat(value.Float(), 'g', -1, 64), nil
	default:
		return "", fmt.Errorf("%w: Content 不支持类型 %T", ErrResponseSerialization, content)
	}
}
