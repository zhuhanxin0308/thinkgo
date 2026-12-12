package openapi

import (
	"net/http"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

// 真实注册与导出均应接受验证器支持的小数、正号与带符号长度。
func TestTypedOperationExportsNoncanonicalNumericRules(t *testing.T) {
	type input struct {
		Score float64 `json:"score" validate:"min:.5|max:1."`
		Count int     `json:"count" validate:"between:+1,02."`
		Code  string  `json:"code" validate:"length:+2"`
	}
	registry, err := NewRegistry(openapi3.Info{Title: "数量", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := RegisterTyped[input, string](registry, http.MethodPost, "/quantity", "quantity", http.StatusOK); err != nil {
		t.Fatal(err)
	}
	data, err := registry.JSON(t.Context())
	if err != nil || !strings.Contains(string(data), `"minimum":0.5`) || !strings.Contains(string(data), `"minLength":2`) || !strings.Contains(string(data), `"x-thinkgo-validation":"between:+1,02."`) {
		t.Fatalf("文档未导出准确约束与原规则：%s，%v", data, err)
	}
}
