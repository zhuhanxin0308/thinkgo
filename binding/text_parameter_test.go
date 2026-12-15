package binding_test

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/binding"
	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/exception"
	"github.com/zhuhanxin0308/thinkgo/v3/route"
)

type addressQuery struct {
	binding.Input
	IP net.IP `query:"ip" validate:"required|ip"`
}

func TestTextParameterIP(t *testing.T) {
	if err := binding.ValidateType(reflect.TypeFor[addressQuery]()); err != nil {
		t.Fatal(err)
	}
	if _, err := route.NewRouter().Get("/address", func(q addressQuery) string { return q.IP.String() }); err != nil {
		t.Fatal(err)
	}
	var input addressQuery
	request := func(query string) *fwcontext.Request {
		return fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/address?"+query, nil))
	}
	const address = "192.0.2.1"
	if err := binding.Bind(request("ip="+address), &input); err != nil || !input.IP.Equal(net.ParseIP(address)) {
		t.Fatalf("合法地址绑定失败 %v，%v", input.IP, err)
	}
	for _, test := range []struct {
		query  string
		status int
		rule   string
	}{
		{"ip=invalid", http.StatusBadRequest, "format"},
		{"ip=192.0.2.1&ip=192.0.2.2", http.StatusBadRequest, "duplicate"},
		{"ip=2001:db8::1", http.StatusUnprocessableEntity, "ip"},
		{"", http.StatusUnprocessableEntity, "required"},
	} {
		err := binding.Bind(request(test.query), &input)
		var failure *exception.HttpException
		if !errors.As(err, &failure) || failure.StatusCode != test.status || input.IP.String() != address {
			t.Fatalf("错误分类或原值异常 %q，%v，%v", test.query, err, input.IP)
		}
		issues, _ := failure.Data["errors"].([]binding.Issue)
		if len(issues) == 0 || issues[0].Field != "query.ip" || issues[0].Rule != test.rule {
			t.Fatalf("字段错误不符 %q，%+v", test.query, issues)
		}
	}
}

type textPair [2]string

func (p *textPair) UnmarshalText(text []byte) error {
	left, right, ok := strings.Cut(string(text), ",")
	if !ok {
		return errors.New("缺少分隔符")
	}
	*p = textPair{left, right}
	return nil
}

func TestTextParameterCollections(t *testing.T) {
	var input struct {
		Pair  *textPair `header:"X-Pair" validate:"required"`
		IPs   []net.IP  `query:"ip"`
		Ports []int     `header:"X-Ports"`
	}
	raw := httptest.NewRequest(http.MethodGet, "/?ip=192.0.2.1&ip=2001:db8::1", nil)
	raw.Header.Set("X-Pair", "a, b")
	raw.Header.Set("X-Ports", "80, 443")
	if err := binding.Bind(fwcontext.MustNewRequest(raw), &input); err != nil {
		t.Fatal(err)
	}
	if input.Pair == nil || *input.Pair != (textPair{"a", " b"}) ||
		!reflect.DeepEqual(input.IPs, []net.IP{net.ParseIP("192.0.2.1"), net.ParseIP("2001:db8::1")}) ||
		!reflect.DeepEqual(input.Ports, []int{80, 443}) {
		t.Fatalf("文本标量与多值参数混淆 %+v", input)
	}
	operation, _, err := binding.Operation(reflect.TypeOf(input), nil, "addresses", http.StatusNoContent)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct{ Parameters []map[string]any }
	if err := json.Unmarshal(operation, &doc); err != nil || len(doc.Parameters) != 3 {
		t.Fatalf("操作参数不完整 %v，%s", err, operation)
	}
	pair, ips, ports := doc.Parameters[0], doc.Parameters[1], doc.Parameters[2]
	if pair["schema"].(map[string]any)["type"] != "string" || pair["style"] != nil || pair["explode"] != nil ||
		ips["style"] != "form" || ips["explode"] != true || ips["schema"].(map[string]any)["items"].(map[string]any)["type"] != "string" ||
		ports["style"] != "simple" || ports["explode"] != false {
		t.Fatalf("参数序列化约定错误 %+v", doc.Parameters)
	}
}
