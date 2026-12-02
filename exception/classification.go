package exception

// frameworkException 标识具有内置 HTTP 分类的错误，让 errors.As 按同一遍历顺序查找所有类别。
type frameworkException interface {
	error
	frameworkException()
}

func (*BusinessException) frameworkException() {}
func (*ValidateException) frameworkException() {}
func (*HttpException) frameworkException()     {}

// classifyException 以错误链中最先遇到的内置异常决定响应和报告；Join 使用分支声明顺序。
func classifyException(value any) frameworkException {
	err, ok := value.(error)
	if !ok || isNilValue(value) {
		return nil
	}
	var known frameworkException
	if safeErrorsAs(err, &known) {
		switch known.(type) {
		case *BusinessException, *ValidateException, *HttpException:
			return known
		}
	}
	// 仅实现特定公开类型 As 的第三方适配器无法匹配包内接口，沿用原来的公开类型优先级。
	var business *BusinessException
	if safeErrorsAs(err, &business) {
		return business
	}
	var validation *ValidateException
	if safeErrorsAs(err, &validation) {
		return validation
	}
	var httpException *HttpException
	if safeErrorsAs(err, &httpException) {
		return httpException
	}
	return nil
}
