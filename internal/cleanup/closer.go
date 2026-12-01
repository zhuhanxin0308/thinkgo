package cleanup

import (
	"context"
	"errors"
	"fmt"
	"io"
)

// CloseContext 归还单个资源。上下文停止等待后继续幂等关闭，只把独立的资源故障计入最终结果。
func CloseContext(result *error, stage string, ctx context.Context, closer io.Closer) {
	if closer == nil {
		return
	}
	run := func(step func() error) {
		Run(result, stage, func() error {
			return Catch(step, func(value any) error { return fmt.Errorf("%s panic: %v", stage, value) })
		})
	}
	contextual, ok := closer.(interface{ CloseContext(context.Context) error })
	if !ok {
		run(closer.Close)
		return
	}
	var fallback bool
	defer func() {
		if fallback {
			run(closer.Close)
		}
	}()
	run(func() error {
		err := contextual.CloseContext(ctx)
		wait := ctx.Err()
		if wait == nil || !errors.Is(err, wait) {
			return err
		}
		// 确认只停止等待后即承担物理归还；后续第三方错误的 Is、Unwrap 也可能异常退出。
		fallback = true
		appendIndependentCloseFailures(result, err, wait)
		return nil
	})
}

// 独立分支一经识别便发布，随后某个诊断或回退关闭异常不能抹去先前结果。
func appendIndependentCloseFailures(result *error, err, wait error) {
	if err == nil {
		return
	}
	if !errors.Is(err, wait) {
		*result = errors.Join(*result, err)
		return
	}
	switch wrapped := err.(type) {
	case interface{ Unwrap() []error }:
		for _, child := range wrapped.Unwrap() {
			appendIndependentCloseFailures(result, child, wait)
		}
	case interface{ Unwrap() error }:
		appendIndependentCloseFailures(result, wrapped.Unwrap(), wait)
	}
}
