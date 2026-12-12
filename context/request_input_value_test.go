package context

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestInputValuePreservesPresenceAndPrecedence(t *testing.T) {
	raw := httptest.NewRequest(http.MethodPost, "/?name=query&city=杭州&city=成都", strings.NewReader(`{"name":" body ","amount":0,"active":false,"note":null,"label":""}`))
	raw.Header.Set("Content-Type", "application/json")
	req := MustNewRequest(raw)
	req.SetRoute("name", "route").SetRoute("city", "route").SetRoute("routeOnly", " yes ")
	req.Filter(strings.TrimSpace)
	all := req.All()
	for _, key := range []string{"name", "city", "amount", "active", "note", "label"} {
		got, ok := req.InputValue(key)
		if !ok || !reflect.DeepEqual(got, all[key]) {
			t.Errorf("单键读取与合并结果不符 %q，得到 %#v，期望 %#v", key, got, all[key])
		}
	}
	if name, _ := req.InputValue("name"); name != "body" {
		t.Errorf("请求体应优先并应用过滤器，得到 %#v", name)
	}
	if _, ok := req.InputValue("routeOnly"); ok || req.Param("routeOnly") != "yes" {
		t.Fatal("路径只参与 Param 合并，动作绑定不能把同一路径当作第二个输入")
	}
	for _, request := range []*Request{nil, {}, req} {
		if got, ok := request.InputValue("missing"); ok || got != nil {
			t.Errorf("缺失的键返回 %#v，存在标记为 %t", got, ok)
		}
	}
}

func TestInputValueOnlyClonesAndFiltersSelectedKey(t *testing.T) {
	req := MustNewRequest(httptest.NewRequest(http.MethodPost, "/?tags=old", nil))
	req.WithGet(map[string]any{"tags": []string{"query"}, "ignored": "unused"})
	req.WithPost(map[string]any{"tags": []string{"一", "二"}})
	req.Filter(func(text string) string {
		if text == "unused" {
			t.Fatal("读取单个键时不应过滤其他键")
		}
		return text
	})
	first, _ := req.InputValue("tags")
	first.([]string)[0] = "改动"
	if got, _ := req.InputValue("tags"); !reflect.DeepEqual(got, []string{"一", "二"}) {
		t.Fatalf("读取结果修改了源数据，得到 %#v", got)
	}
	req.WithPost(map[string]any{})
	if got, _ := req.InputValue("tags"); !reflect.DeepEqual(got, []string{"query"}) {
		t.Fatalf("未读取新的参数覆盖，得到 %#v", got)
	}
}
