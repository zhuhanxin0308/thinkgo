package log

import (
	"context"
	"errors"
	"io"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/cleanup"
)

type exitingLogDriver struct {
	failingDriver
	saveStarted chan struct{}
	exitClose   bool
	closed      atomic.Int64
}

func (driver *exitingLogDriver) SaveEntries([]*LogEntry) error {
	if driver.saveStarted != nil {
		close(driver.saveStarted)
		runtime.Goexit()
	}
	return driver.saveErr
}

func (driver *exitingLogDriver) Close() error {
	driver.closed.Add(1)
	if driver.exitClose {
		runtime.Goexit()
	}
	return driver.closeErr
}

type exitingFallbackWriter struct{}

func (exitingFallbackWriter) Write([]byte) (int, error) {
	runtime.Goexit()
	return 0, nil
}

// 不同入队屏障触发的异常保存必须保留该批失败，并继续向健康驱动投递。
func TestAsyncDriverExitSettlesEveryFlushTrigger(t *testing.T) {
	for _, trigger := range []string{"满批", "定时", "显式刷新", "关闭排空"} {
		t.Run(trigger, func(t *testing.T) {
			bad := &exitingLogDriver{saveStarted: make(chan struct{})}
			healthy := newMockDriver()
			logger := NewLog(bad, healthy)
			logger.SetFallbackWriter(io.Discard)
			batchSize, interval := 2, time.Hour
			if trigger == "满批" {
				batchSize = 1
			} else if trigger == "定时" {
				interval = time.Millisecond
			}
			if err := logger.SetBufferSize(batchSize); err != nil {
				t.Fatal(err)
			}
			if err := logger.SetFlushInterval(interval); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			logger.Info("已接收")
			if trigger == "满批" || trigger == "定时" {
				select {
				case <-bad.saveStarted:
				case <-ctx.Done():
					t.Fatal("驱动没有进入相应的刷盘路径")
				}
			}
			var err error
			if trigger == "关闭排空" {
				err = logger.CloseContext(ctx)
			} else {
				err = logger.Flush(ctx)
			}
			if !errors.Is(err, cleanup.ErrAborted) {
				t.Fatalf("应返回驱动退出诊断，实际 %v", err)
			}
			entries := healthy.allEntries()
			if len(entries) != 1 || entries[0].Message != "已接收" || logger.DriverErrorCount() != 1 {
				t.Fatalf("后继驱动应收到该条日志，条数 %d，错误次数 %d", len(entries), logger.DriverErrorCount())
			}
			closeErr := logger.CloseContext(ctx)
			if trigger == "关闭排空" && closeErr != err || trigger != "关闭排空" && closeErr != nil {
				t.Fatalf("重复关闭或已刷新错误未正确结算: %v", closeErr)
			}
		})
	}
}

// 关停中的驱动在任意位置退出时，其余驱动、子通道及并发关闭者仍须完成。
func TestClosingDriverExitDrainsRemainingResources(t *testing.T) {
	for _, exitIndex := range []int{0, 1} {
		drivers := []*exitingLogDriver{{}, {}, {}}
		drivers[exitIndex].exitClose = true
		childFailure := errors.New("子通道关闭失败")
		childDriver := &countingCloseDriver{closeErr: childFailure}
		logger := NewLog(drivers[0], drivers[1], drivers[2])
		logger.SetFallbackWriter(io.Discard)
		child := NewLog(childDriver)
		child.SetFallbackWriter(io.Discard)
		if err := logger.RegisterChannel("child", child); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		results := make(chan error, 2)
		for range 2 {
			go func() { results <- logger.CloseContext(ctx) }()
		}
		first, second := <-results, <-results
		cancel()
		if !errors.Is(first, cleanup.ErrAborted) || !errors.Is(first, childFailure) || first != second {
			t.Fatalf("退出位置 %d 的关停结果没有结算全部资源: %v / %v", exitIndex, first, second)
		}
		for _, driver := range drivers {
			if driver.closed.Load() != 1 {
				t.Fatalf("驱动应只关闭一次，实际 %d", driver.closed.Load())
			}
		}
		if childDriver.closeCount() != 1 {
			t.Fatal("子通道未正常收尾")
		}
	}
}

// 同步兜底写入保留调用方的退出语义，后续报告可继续。异步报告退出也不能终止刷盘。
func TestFallbackWriterExitPreservesErrorsAndUnlocks(t *testing.T) {
	for _, asynchronous := range []bool{false, true} {
		failure := errors.New("持久化失败")
		healthy := newMockDriver()
		logger := NewLog(&failingDriver{writeErr: failure, saveErr: failure}, healthy)
		logger.SetFallbackWriter(exitingFallbackWriter{})
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		if asynchronous {
			logger.Info("第一条")
			err := logger.Flush(ctx)
			if !errors.Is(err, failure) || !errors.Is(err, cleanup.ErrAborted) || len(healthy.allEntries()) != 1 {
				cancel()
				t.Fatalf("异步保存遗漏原始错误、兜底退出或后继驱动: %v", err)
			}
		} else {
			exited := make(chan struct{})
			go func() {
				defer close(exited)
				logger.Write("第一条", LevelError)
				t.Error("兜底写入的同步 Goexit 被吞掉")
			}()
			<-exited
			if err := logger.Flush(ctx); !errors.Is(err, failure) || !errors.Is(err, cleanup.ErrAborted) {
				cancel()
				t.Fatalf("同步写入遗漏原始错误或兜底退出: %v", err)
			}
		}
		logger.SetFallbackWriter(io.Discard)
		done := make(chan struct{})
		go func() { defer close(done); logger.Write("第二条", LevelError) }()
		select {
		case <-done:
		case <-ctx.Done():
			cancel()
			t.Fatal("兜底写入退出后诊断锁未释放")
		}
		if err := logger.CloseContext(ctx); !errors.Is(err, failure) || logger.DriverErrorCount() != 2 {
			cancel()
			t.Fatalf("后续报告和关闭应完成，错误 %v，次数 %d", err, logger.DriverErrorCount())
		}
		cancel()
	}
}
