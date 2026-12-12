package binding

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

// 合法默认值只填缺失字段；客户端提交义务与提交后非空约束分别对照绑定器。
func TestSchemaDescribesDefaultedRequiredRequestFields(t *testing.T) {
	type nested struct {
		Currency string `json:"currency" default:"CNY" validate:"required"`
	}
	type input struct {
		Locale string  `json:"locale" default:"zh-cn" validate:"required"`
		Meta   *nested `json:"meta"`
		Query  string  `query:"language" default:"zh" validate:"required"`
		Header string  `header:"X-Tenant" default:"demo" validate:"required"`
		Cookie string  `cookie:"theme" default:"light" validate:"required"`
		Path   string  `path:"id" default:"current" validate:"required"`
	}
	for _, tc := range []struct{ body, locale, currency string }{
		{`{"meta":{}}`, "zh-cn", "CNY"},
		{`{"locale":"en","meta":{"currency":"USD"}}`, "en", "USD"},
	} {
		var target input
		if err := Bind(bindingRequest(t, tc.body), &target); err != nil || target.Locale != tc.locale || target.Meta.Currency != tc.currency || target.Query != "zh" || target.Header != "demo" || target.Cookie != "light" {
			t.Fatalf("绑定默认值与提供的值失败：%+v，%v", target, err)
		}
	}
	for _, body := range []string{`{"locale":null}`, `{"locale":""}`, `{"meta":{"currency":""}}`} {
		if err := Bind(bindingRequest(t, body), new(input)); err == nil {
			t.Errorf("显式空值不应使用默认值：%s", body)
		}
	}
	op, schemas, err := Operation(reflect.TypeFor[input](), nil, "defaultLocale", http.StatusOK)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		RequestBody struct{ Required bool }
		Parameters  []struct {
			In       string
			Required bool
		}
	}
	if err := json.Unmarshal(op, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.RequestBody.Required || len(doc.Parameters) != 4 {
		t.Errorf("所有必填值均有默认时，整个请求体可以省略：%s", op)
	}
	for _, param := range doc.Parameters {
		if param.Required != (param.In == "path") {
			t.Errorf("来源 %s 的必交标记错误：%v", param.In, param.Required)
		}
	}
	var components map[string]struct {
		Required   []string
		Properties map[string]json.RawMessage
	}
	if err := json.Unmarshal(schemas, &components); err != nil {
		t.Fatal(err)
	}
	for _, obj := range components {
		for _, name := range []string{"locale", "currency"} {
			schema, exists := obj.Properties[name]
			if exists && (len(obj.Required) != 0 || !strings.Contains(string(schema), `"minLength":1`) || !strings.Contains(string(schema), `"default":`)) {
				t.Errorf("%s 的必交与非空合同混淆：%s", name, schemas)
			}
		}
	}
	type formInput struct {
		Locale string `form:"locale" default:"en" validate:"required"`
		Name   string `form:"name" validate:"required"`
	}
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("name=Ada"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var dest formInput
	if err := Bind(fwcontext.MustNewRequest(req), &dest); err != nil || dest.Locale != "en" {
		t.Fatalf("表单缺失字段应取默认值：%+v %v", dest, err)
	}
	op, schemas, err = Operation(reflect.TypeFor[formInput](), nil, "mixedForm", http.StatusOK)
	if err != nil || !strings.Contains(string(op), `"required":true`) || !strings.Contains(string(schemas), `"required":["name"]`) {
		t.Errorf("混合表单只应强制要求无默认值的 name：%s %s %v", op, schemas, err)
	}
}
