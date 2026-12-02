package database

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/cachevalue"
)

// 前缀不可能出现在合法裸 JSON 开头，避免用户对象或字符串冒充内部类型信封。
const databaseValuePrefix = "!thinkgo-cache-value-v1\n"

func encodeDatabaseCacheValue(value interface{}) ([]byte, error) {
	if err := cachevalue.ValidateNumber(value); err != nil {
		return nil, err
	}
	encoded, kind := cachevalue.EncodeInteger(value)
	if kind == "" {
		return json.Marshal(value)
	}
	payload, err := json.Marshal([2]interface{}{kind, encoded})
	if err != nil {
		return nil, err
	}
	return append([]byte(databaseValuePrefix), payload...), nil
}

func decodeDatabaseCacheValue(raw interface{}) (interface{}, error) {
	encoded, err := databaseCacheBytes(raw)
	if err != nil {
		return nil, err
	}
	payload, typed := bytes.CutPrefix(encoded, []byte(databaseValuePrefix))
	if !typed {
		payload = encoded
	}
	// 所有裸 JSON 数字都保留文本，旧记录不能凭值大小猜测原 Go 类型。
	value, err := decodeCounterJSON(payload)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorruptCacheEntry, err)
	}
	if !typed {
		return value, nil
	}
	fields, ok := value.([]interface{})
	if !ok || len(fields) != 2 {
		return nil, ErrCorruptCacheEntry
	}
	kind, ok := fields[0].(string)
	if !ok || kind == "" {
		return nil, ErrCorruptCacheEntry
	}
	value, err = cachevalue.DecodeInteger(fields[1], kind)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrCorruptCacheEntry, err)
	}
	return value, nil
}
