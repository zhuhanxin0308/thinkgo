package exception

import "reflect"

// frameworkException 标识具有内置 HTTP 分类的错误，让 errors.As 按同一遍历顺序查找所有类别。
type frameworkException interface {
	error
	frameworkException()
}

func (*BusinessException) frameworkException() {}
func (*ValidateException) frameworkException() {}
func (*HttpException) frameworkException()     {}

// classifyException 以错误树中最先遇到的内置异常决定响应和报告，顺序与标准错误遍历一致。
func classifyException(value any) frameworkException {
	err, _ := value.(error)
	return firstException(err, make(map[error]struct{}))
}

func firstException(err error, visited map[error]struct{}) (found frameworkException) {
	// 第三方 Unwrap 异常时跳过当前分支，其他并列原因仍可以分类。
	defer func() { _ = recover() }()
	for !isNilValue(err) {
		switch err.(type) {
		case *BusinessException, *ValidateException, *HttpException:
			return err.(frameworkException)
		}
		if reflect.ValueOf(err).Comparable() {
			if _, seen := visited[err]; seen {
				return nil
			}
			visited[err] = struct{}{}
		}
		if adapter, ok := err.(exceptionAdapter); ok {
			if match := adaptedException(adapter); match != nil {
				return match
			}
		}
		switch wrapped := err.(type) {
		case interface{ Unwrap() error }:
			err = wrapped.Unwrap()
		case interface{ Unwrap() []error }:
			for _, cause := range wrapped.Unwrap() {
				if match := firstException(cause, visited); match != nil {
					return match
				}
			}
			return nil
		default:
			return nil
		}
	}
	return nil
}

type exceptionAdapter interface{ As(any) bool }

// 先询问透明适配器的外层分类，具体类型适配器则仅在当前节点采用原有优先级。
func adaptedException(adapter exceptionAdapter) frameworkException {
	var known frameworkException
	if safeAdapterAs(adapter, &known) {
		switch known.(type) {
		case *BusinessException, *ValidateException, *HttpException:
			return known
		}
	}
	var business *BusinessException
	if safeAdapterAs(adapter, &business) {
		return business
	}
	var validation *ValidateException
	if safeAdapterAs(adapter, &validation) {
		return validation
	}
	var httpException *HttpException
	if safeAdapterAs(adapter, &httpException) {
		return httpException
	}
	return nil
}

func safeAdapterAs(adapter exceptionAdapter, target any) (matched bool) {
	defer func() { _ = recover() }()
	return adapter.As(target) && !isNilValue(reflect.ValueOf(target).Elem().Interface())
}
