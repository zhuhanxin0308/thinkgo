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
	return onlyCauses(err, true, unsupportedOnly)
}

type writeRefusal struct{ error }

func (e writeRefusal) Unwrap() error { return e.error }

// RefuseWrite 标记框架拦截了本次操作；底层传输或提交钩子可以独立返回同名标准错误。
func RefuseWrite(cause error) error { return writeRefusal{cause} }

// CommitOutcome 区分已送达的替代响应与真正的传输失败，保留错误的原始身份。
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
	return onlyCauses(err, optionalFlush, handledOperation)
}

// IsOnlyWriteRefusal 用于交付延迟写入的错误，保留已成功送达的替代响应与真实传输失败的差别。
func IsOnlyWriteRefusal(err error) bool {
	return onlyCauses(err, false, refusedOnly)
}

type causeFilter uint8

const (
	unsupportedOnly causeFilter = iota
	refusedOnly
	handledOperation
)

func onlyCauses(err error, optionalFlush bool, filter causeFilter) bool {
	if err == nil {
		return false
	}
	remaining := maxUnsupportedErrorNodes
	return onlyCause(err, &remaining, optionalFlush, filter)
}

func onlyCause(err error, remaining *int, optionalFlush bool, filter causeFilter) bool {
	if err == nil {
		return true
	}
	if *remaining <= 0 {
		return false
	}
	*remaining--
	switch outcome := err.(type) {
	case writeRefusal:
		return filter != unsupportedOnly
	case commitOutcome:
		return filter == handledOperation && !outcome.transportFailed
	}
	switch wrapper := err.(type) {
	case interface{ Unwrap() []error }:
		found := false
		for _, cause := range wrapper.Unwrap() {
			found = found || cause != nil
			if !onlyCause(cause, remaining, optionalFlush, filter) {
				return false
			}
		}
		return found
	case interface{ Unwrap() error }:
		if cause := wrapper.Unwrap(); cause != nil {
			return onlyCause(cause, remaining, optionalFlush, filter)
		}
	}
	return optionalFlush && (errors.Is(err, http.ErrNotSupported) || errors.Is(err, errors.ErrUnsupported))
}
