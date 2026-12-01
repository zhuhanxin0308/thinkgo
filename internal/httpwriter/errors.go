// Package httpwriter 提供响应写入边界共用的错误判定。
package httpwriter

import (
	"errors"
	"net/http"
)

// 限制扩展错误的遍历量；循环或过大的错误图保守地按真实失败返回。
const maxUnsupportedErrorNodes = 64

// IsOnlyUnsupported 仅在所有可见原因都表示不支持可选能力时返回 true。
// errors.Is 只要求任一原因匹配，不能用于忽略混有网络失败的联合错误。
func IsOnlyUnsupported(err error) bool {
	if err == nil {
		return false
	}
	remaining := maxUnsupportedErrorNodes
	return onlyUnsupported(err, &remaining)
}

func onlyUnsupported(err error, remaining *int) bool {
	if err == nil {
		return true
	}
	if *remaining <= 0 {
		return false
	}
	*remaining--
	switch wrapper := err.(type) {
	case interface{ Unwrap() []error }:
		found := false
		for _, cause := range wrapper.Unwrap() {
			found = found || cause != nil
			if !onlyUnsupported(cause, remaining) {
				return false
			}
		}
		return found
	case interface{ Unwrap() error }:
		if cause := wrapper.Unwrap(); cause != nil {
			return onlyUnsupported(cause, remaining)
		}
	}
	return errors.Is(err, http.ErrNotSupported) || errors.Is(err, errors.ErrUnsupported)
}
