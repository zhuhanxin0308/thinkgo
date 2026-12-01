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
