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
	return onlyCauses(err, true, false)
}

// ErrContentLengthRefused 仅表示框架在写入底层之前拦截了越界实体；底层可以独立返回同名标准错误。
var ErrContentLengthRefused = CommitOutcome(http.ErrContentLength, nil)

// IsContentLengthRefusal 排除附带真实传输错误的联合错误。
func IsContentLengthRefusal(err error) bool {
	return errors.Is(err, ErrContentLengthRefused) && IsHandledCommit(err, false)
}

// CommitOutcome 区分不影响已提交响应的操作拒绝与真正的传输失败，保留错误的原始身份。
func CommitOutcome(commitErr, transportErr error) error {
	if commitErr == nil {
		return transportErr
	}
	return commitOutcome{errors.Join(commitErr, transportErr), transportErr != nil}
}

type commitOutcome struct {
	error
	transportFailed bool
}

func (e commitOutcome) Unwrap() error { return e.error }

// IsHandledCommit 检查全部原因是否只拒绝了本次操作。可选刷新还可同时不受支持。
func IsHandledCommit(err error, optionalFlush bool) bool {
	return onlyCauses(err, optionalFlush, true)
}

func onlyCauses(err error, optionalFlush, allowCommit bool) bool {
	if err == nil {
		return false
	}
	remaining := maxUnsupportedErrorNodes
	return onlyCause(err, &remaining, optionalFlush, allowCommit)
}

func onlyCause(err error, remaining *int, optionalFlush, allowCommit bool) bool {
	if err == nil {
		return true
	}
	if *remaining <= 0 {
		return false
	}
	*remaining--
	if outcome, ok := err.(commitOutcome); ok {
		return allowCommit && !outcome.transportFailed
	}
	switch wrapper := err.(type) {
	case interface{ Unwrap() []error }:
		found := false
		for _, cause := range wrapper.Unwrap() {
			found = found || cause != nil
			if !onlyCause(cause, remaining, optionalFlush, allowCommit) {
				return false
			}
		}
		return found
	case interface{ Unwrap() error }:
		if cause := wrapper.Unwrap(); cause != nil {
			return onlyCause(cause, remaining, optionalFlush, allowCommit)
		}
	}
	return optionalFlush && (errors.Is(err, http.ErrNotSupported) || errors.Is(err, errors.ErrUnsupported))
}
