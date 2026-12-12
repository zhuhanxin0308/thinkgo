package cache

import (
	"errors"
	"fmt"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/cachevalue"
)

// ErrInvalidCacheValue 表示缓存值无法满足公开的编码或独立快照合同。
var ErrInvalidCacheValue = errors.New("缓存值编码无效")

// validateCacheNumber 在写入前拒绝非法数字文本，所有后端保留相同失败语义。
func validateCacheNumber(value interface{}) error {
	if err := cachevalue.ValidateNumber(value); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidCacheValue, err)
	}
	return nil
}
