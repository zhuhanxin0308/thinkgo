package framework_test

import (
	"errors"
	"testing"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/validate"
)

// TestControllerValidateSeparatesDataAndConfigurationErrors 验证控制器便捷方法保留新验证 API 的错误边界。
func TestControllerValidateSeparatesDataAndConfigurationErrors(t *testing.T) {
	controller := &framework.Controller{}
	result, err := controller.ValidateResult(map[string]interface{}{}, map[string]string{"name": "required"})
	if err != nil || result.Valid() || result.Violations()[0].Field != "name" {
		t.Fatalf("数据违规应通过 Result 返回: result=%#v err=%v", result, err)
	}

	result, err = controller.ValidateResult(map[string]interface{}{}, map[string]string{"name": "requried"})
	if !errors.Is(err, validate.ErrUnknownRule) || !result.Valid() {
		t.Fatalf("规则配置错误应通过 error 返回: result=%#v err=%v", result, err)
	}
}
