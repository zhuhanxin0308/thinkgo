package cache

import (
	"fmt"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/snapshot"
)

// copyRememberResult 只复制成功结果，保留具体类型和原有错误返回语义。
func copyRememberResult(value interface{}, err error) (interface{}, error) {
	if err != nil {
		return value, err
	}
	copied, err := snapshot.Copy(value)
	if err != nil {
		return nil, fmt.Errorf("%w: Remember 返回值无法安全复制: %w", ErrInvalidCacheValue, err)
	}
	return copied, nil
}

// prepareRememberValue 在写回前隔离回调原值、共享结果和存储输入。
// 驱动及业务序列化器可以保留或修改输入，因此不能把共享结果本身交给它们。
func prepareRememberValue(value interface{}) (private, stored interface{}, err error) {
	private, err = copyRememberResult(value, nil)
	if err != nil {
		return nil, nil, err
	}
	stored, err = copyRememberResult(private, nil)
	if err != nil {
		return nil, nil, err
	}
	return private, stored, nil
}
