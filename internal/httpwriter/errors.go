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
	return onlyCauses(err, true, 0)
}

// CommitOutcome 区分已送达的替代响应与真正的传输失败，保留错误的原始身份。
func CommitOutcome(commitErr, transportErr error) error {
	if commitErr == nil {
		return transportErr
	}
	var kind outcomeKind
	if transportErr == nil {
		kind = deliveredCommit
	}
	return commitOutcome{errors.Join(commitErr, transportErr), kind}
}

// RefuseWrite 标记本次业务操作被拒绝，且没有破坏现有传输。
func RefuseWrite(cause error) error {
	if cause == nil {
		return nil
	}
	return commitOutcome{cause, refusedWrite}
}

type outcomeKind uint8

const (
	refusedWrite outcomeKind = 1 << iota
	deliveredCommit
)

type commitOutcome struct {
	error
	kind outcomeKind
}

func (e commitOutcome) Unwrap() error { return e.error }

// IsHandledCommit 检查全部原因是否只拒绝了本次操作。可选刷新还可同时不受支持。
func IsHandledCommit(err error, optionalFlush bool) bool {
	return onlyCauses(err, optionalFlush, deliveredCommit|refusedWrite)
}

// IsOnlyWriteRefusal 在首次实际刷新缓冲时区分仍须交给业务的拒写与已经处理的替代响应。
func IsOnlyWriteRefusal(err error) bool { return onlyCauses(err, false, refusedWrite) }

func onlyCauses(err error, optionalFlush bool, allowed outcomeKind) bool {
	if err == nil {
		return false
	}
	remaining := maxUnsupportedErrorNodes
	return onlyCause(err, &remaining, optionalFlush, allowed)
}

func onlyCause(err error, remaining *int, optionalFlush bool, allowed outcomeKind) bool {
	if err == nil {
		return true
	}
	if *remaining <= 0 {
		return false
	}
	*remaining--
	if outcome, ok := err.(commitOutcome); ok {
		return outcome.kind&allowed != 0
	}
	switch wrapper := err.(type) {
	case interface{ Unwrap() []error }:
		found := false
		for _, cause := range wrapper.Unwrap() {
			found = found || cause != nil
			if !onlyCause(cause, remaining, optionalFlush, allowed) {
				return false
			}
		}
		return found
	case interface{ Unwrap() error }:
		if cause := wrapper.Unwrap(); cause != nil {
			return onlyCause(cause, remaining, optionalFlush, allowed)
		}
	}
	return optionalFlush && (errors.Is(err, http.ErrNotSupported) || errors.Is(err, errors.ErrUnsupported))
}
