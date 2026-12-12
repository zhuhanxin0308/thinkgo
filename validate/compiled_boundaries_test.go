package validate

import (
	"encoding/json"
	"strconv"
	"sync"
	"testing"
)

// 并发订单验证共享同一份精确常量，各次输入不能改变边界或显示参数。
func TestCompiledBoundariesPreserveExactConcurrentComparisons(t *testing.T) {
	rules := map[string]string{"quantity": "between:+9007199254740993,9007199254740995|min:9.007199254740993e15|lt:9007199254740996"}
	validator := NewValidator().SetRules(rules)
	var group sync.WaitGroup
	for i := range 12 {
		group.Go(func() {
			for offset := range 5 {
				value := int64(9007199254740992) + int64((i+offset)%5)
				result, err := validator.Validate(map[string]any{"quantity": json.Number(strconv.FormatInt(value, 10))})
				want := value >= 9007199254740993 && value <= 9007199254740995
				if err != nil || result.Valid() != want {
					t.Errorf("数量 %d 判定 %v，错误 %v", value, result.Valid(), err)
				} else if !want && result.Violations()[0].Param != "+9007199254740993,9007199254740995" {
					t.Error("展示用的原始边界改变了")
				}
			}
		})
	}
	group.Wait()
}

// 紧凑指数可以展开为数千字节，合法的大计划仍可执行，但不能挤占两个进程缓存。
func TestLargeCompiledNumericBoundariesStayOutOfProcessCaches(t *testing.T) {
	rules := make(map[string]string)
	for i := range 32 {
		rules["amount"+strconv.Itoa(i)] = "lt:1e8192"
	}
	key, ok := sharedValidationPlanKey(rules, nil, "")
	if !ok {
		t.Fatal("规则文本本身应在预算内")
	}
	result, err := ValidateRules(map[string]any{"amount0": json.Number("1e8191")}, rules)
	if err != nil || !result.Valid() {
		t.Fatalf("合法大边界仍须正确执行：%v，%v", result.Errors(), err)
	}
	if _, ok := processValidationPlanCache.load(key); ok {
		t.Error("共享计划保留了超过预算的数值常量")
	}
	if _, ok := processValidatorCache.load(key); ok {
		t.Error("共享验证器绕过了相同的常量预算")
	}
}
