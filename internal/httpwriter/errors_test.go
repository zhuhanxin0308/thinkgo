package httpwriter

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
)

type cyclicError struct{}

func (*cyclicError) Error() string   { return "循环错误" }
func (e *cyclicError) Unwrap() error { return e }

type emptyJoinedError struct{}

func (emptyJoinedError) Error() string   { return "没有可见原因" }
func (emptyJoinedError) Unwrap() []error { return []error{nil} }

type declinedError struct{}

func (declinedError) Error() string        { return "明确不支持" }
func (declinedError) Unwrap() error        { return nil }
func (declinedError) Is(target error) bool { return target == errors.ErrUnsupported }

func TestOnlyUnsupportedPreservesEveryIndependentFailure(t *testing.T) {
	for _, fixture := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"http", http.ErrNotSupported, true},
		{"standard", errors.ErrUnsupported, true},
		{"controller-wrapper", fmt.Errorf("控制器: %w", http.ErrNotSupported), true},
		{"custom", declinedError{}, true},
		{"unsupported-joined", errors.Join(http.ErrNotSupported, fmt.Errorf("包装: %w", errors.ErrUnsupported)), true},
		{"network-joined", errors.Join(http.ErrNotSupported, io.ErrClosedPipe), false},
		{"network-wrapped", fmt.Errorf("发送失败: %w", errors.Join(io.ErrUnexpectedEOF, http.ErrNotSupported)), false},
		{"network", io.ErrClosedPipe, false},
		{"empty-joined", emptyJoinedError{}, false},
		{"cycle", &cyclicError{}, false},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			if got := IsOnlyUnsupported(fixture.err); got != fixture.want {
				t.Fatalf("不得丢弃独立的传输失败：got=%t want=%t", got, fixture.want)
			}
		})
	}
}

// 相同哨兵可以由钩子、可选刷新和传输分别返回，调用方必须按来源决定是否结束响应。
func TestCommitOutcomePreservesTransportProvenance(t *testing.T) {
	sentinel := http.ErrNotSupported
	completed := CommitOutcome(sentinel, nil)
	truncated := CommitOutcome(sentinel, sentinel)
	if !errors.Is(completed, sentinel) || !errors.Is(truncated, sentinel) {
		t.Fatal("提交结果未保留原始错误身份")
	}
	if IsOnlyUnsupported(completed) || !IsHandledCommit(completed, false) || IsHandledCommit(truncated, true) {
		t.Fatal("已完成的替代响应与真实传输失败未正确区分")
	}
	withOptionalFlush := errors.Join(completed, fmt.Errorf("可选刷新：%w", sentinel))
	if !IsHandledCommit(withOptionalFlush, true) || IsHandledCommit(withOptionalFlush, false) {
		t.Fatal("必需写入和可选刷新应分别分类")
	}
	for _, transportErr := range []error{io.ErrClosedPipe, io.ErrShortWrite} {
		if IsHandledCommit(errors.Join(completed, transportErr), true) {
			t.Fatalf("错误树中的独立传输失败不得被忽略：%v", transportErr)
		}
	}
	if CommitOutcome(nil, nil) != nil || CommitOutcome(nil, io.ErrClosedPipe) != io.ErrClosedPipe {
		t.Fatal("未运行钩子时应保留独立传输结果")
	}
}

// 来源相同才可认定整棵错误树只含拒写；循环和其他独立原因都应有界失败。
func TestWriteRefusalRequiresEveryCause(t *testing.T) {
	refused := RefuseWrite(http.ErrContentLength)
	if !IsOnlyWriteRefusal(fmt.Errorf("业务包装：%w", refused)) || !IsHandledCommit(refused, false) || !errors.Is(refused, http.ErrContentLength) {
		t.Fatal("业务拒写丢失了自身身份或原始哨兵")
	}
	for _, other := range []error{http.ErrContentLength, CommitOutcome(http.ErrContentLength, nil), io.ErrUnexpectedEOF, &cyclicError{}} {
		if IsOnlyWriteRefusal(errors.Join(refused, other)) {
			t.Fatal("独立原因被归类为普通写入拒绝")
		}
	}
}
