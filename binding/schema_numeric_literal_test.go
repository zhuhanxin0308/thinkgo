package binding

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// 验证器接受的十进制写法在文档里必须是等值 JSON 数字，规则扩展仍保留原文。
func TestSchemaNormalizesValidatedNumericLiteralsExactly(t *testing.T) {
	type input struct {
		Score  float64     `json:"score" validate:"min:.5|max:1."`
		Count  int         `json:"count" validate:"between:+1,02."`
		Code   string      `json:"code" validate:"length:+02"`
		Amount json.Number `json:"amount" validate:"gt:+9007199254740993|lt:0001.e+18"`
	}
	if err := ValidateType(reflect.TypeFor[input]()); err != nil {
		t.Fatal(err)
	}
	var target input
	if err := Bind(bindingRequest(t, `{"score":0.5,"count":2,"code":"ok","amount":9007199254740994}`), &target); err != nil {
		t.Fatal(err)
	}
	if err := Bind(bindingRequest(t, `{"amount":9007199254740993}`), new(input)); err == nil {
		t.Fatal("严格大整数下界未在运行时生效")
	}
	_, schemas, err := Operation(reflect.TypeFor[input](), nil, "amounts", http.StatusOK)
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{`"minimum":0.5`, `"maximum":1`, `"minimum":1`, `"maximum":2`, `"minLength":2`, `"maxLength":2`, `"exclusiveMinimum":9007199254740993`, `"exclusiveMaximum":1e+18`, `"x-thinkgo-validation":"between:+1,02."`} {
		if !strings.Contains(string(schemas), fragment) {
			t.Errorf("缺少边界或原始规则 %s：%s", fragment, schemas)
		}
	}
}
