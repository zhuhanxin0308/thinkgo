package log

import (
	"bytes"
	"errors"
	"io"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/cleanup"
)

type reviewLifetimeError struct {
	released atomic.Bool
	calls    atomic.Int32
}

func (cause *reviewLifetimeError) Error() string {
	cause.calls.Add(1)
	if cause.released.Load() {
		runtime.Goexit()
	}
	return "写入期间的诊断"
}

// 已发布的错误应保留发生时的描述，读取错误文本不能再次执行驱动代码。
func TestPublishedLogErrorCanBeFormattedAfterDriverRelease(t *testing.T) {
	cause := new(reviewLifetimeError)
	logger := NewLog(&failingDriver{writeErr: cause})
	var fallback bytes.Buffer
	logger.SetFallbackWriter(&fallback)
	logger.Write("结算", LevelError)
	cause.released.Store(true)
	err := logger.Close()
	if !errors.Is(err, cause) {
		t.Fatal("丢失驱动错误身份")
	}
	done := make(chan struct{})
	var diagnostic string
	go func() {
		defer close(done)
		diagnostic = err.Error()
	}()
	<-done
	if !strings.Contains(diagnostic, "写入期间的诊断") || !strings.Contains(fallback.String(), "写入期间的诊断") || cause.calls.Load() != 1 {
		t.Fatal("读取关停错误时重新执行了已释放的扩展代码，调用方未取得诊断文本")
	}
}

type fallbackCauseWriter struct{ cause error }

func (writer fallbackCauseWriter) Write([]byte) (int, error) { return 0, writer.cause }

// 格式化自身退出时仍要保存驱动和兜底两种来源的错误身份，诊断接收者可正常读取结果。
func TestPublishedLogErrorSurvivesFormatterExit(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		cause := new(reviewLifetimeError)
		cause.released.Store(true)
		var writer io.Writer = io.Discard
		var failure error = cause
		stage := "日志驱动"
		if fallback {
			failure = errors.New("写入失败")
			writer = fallbackCauseWriter{cause}
			stage = "日志兜底输出失败"
		}
		logger := NewLog(&failingDriver{saveErr: failure})
		logger.SetFallbackWriter(writer)
		logger.Info("结算")
		err := logger.Close()
		if !errors.Is(err, cause) || !errors.Is(err, cleanup.ErrAborted) {
			t.Fatal("驱动或兜底错误格式化退出后丢失原因")
		}
		done := make(chan struct{})
		var message string
		go func() { defer close(done); message = err.Error() }()
		<-done
		if !strings.Contains(message, stage) || cause.calls.Load() != 1 {
			t.Fatal("错误格式化退出后未发布可读的固定诊断")
		}
	}
}
