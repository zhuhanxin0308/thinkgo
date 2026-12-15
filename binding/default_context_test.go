package binding

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

func TestDefaultContextDateRange(t *testing.T) {
	type DateEnd struct {
		To string `query:"to" default:"2026-01-31" validate:"required|date|afterField:from"`
	}
	type period struct {
		Input
		DateEnd
		From string `query:"from" default:"2026-01-01" validate:"required|date"`
	}
	if _, err := CompileCall(reflect.TypeFor[func(period)](), false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Operation(reflect.TypeFor[period](), nil, "period", http.StatusNoContent); err != nil {
		t.Fatal(err)
	}
	var input period
	for _, test := range []struct{ query, from, to string }{
		{"", "2026-01-01", "2026-01-31"},
		{"from=2026-01-02", "2026-01-02", "2026-01-31"},
		{"to=2026-02-01", "2026-01-01", "2026-02-01"},
		{"from=2026-02-01&to=2026-02-02", "2026-02-01", "2026-02-02"},
	} {
		request := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/?"+test.query, nil))
		if err := Bind(request, &input); err != nil || input.From != test.from || input.To != test.to {
			t.Fatalf("日期范围绑定错误 %q，%+v，%v", test.query, input, err)
		}
	}
	original := input
	for _, query := range []string{"from=2026-02-01", "to=2026-01-01"} {
		request := fwcontext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/?"+query, nil))
		err := Bind(request, &input)
		requireIssue137BindingFailure(t, err, http.StatusUnprocessableEntity, "query.to", "afterField")
		if input != original {
			t.Fatalf("日期校验失败后目标被改写 %+v", input)
		}
	}
}

func TestDefaultContextRequestDependency(t *testing.T) {
	var input struct {
		Period struct {
			From string `json:"from"`
			To   string `json:"to" default:"2026-01-31" validate:"afterField:from|before:end"`
			End  string `json:"end"`
		} `json:"period"`
	}
	if err := Bind(bindingRequest(t, `{"period":{"from":"2026-01-01","end":"2026-02-01"}}`), &input); err != nil || input.Period.To != "2026-01-31" {
		t.Fatalf("未使用请求中的日期 %+v，%v", input, err)
	}
	for _, body := range []string{
		`{"period":{"end":"2026-02-01"}}`,
		`{"period":{"from":"2026-02-01","end":"2026-03-01"}}`,
	} {
		err := Bind(bindingRequest(t, body), &input)
		requireIssue137BindingFailure(t, err, http.StatusUnprocessableEntity, "body.period.to", "afterField")
	}
}

func TestDefaultContextCrossFieldRules(t *testing.T) {
	var input struct {
		Name    string `json:"name" default:"Ada" validate:"confirm|different:other"`
		Confirm string `json:"name_confirm"`
		Other   string `json:"other" default:"Grace"`
	}
	if err := Bind(bindingRequest(t, `{"name_confirm":"Ada"}`), &input); err != nil {
		t.Fatal(err)
	}
	err := Bind(bindingRequest(t, `{"name_confirm":"Bob"}`), &input)
	requireIssue137BindingFailure(t, err, http.StatusUnprocessableEntity, "body.name", "confirm")
}

func TestDefaultContextRejectsKnownViolations(t *testing.T) {
	for _, definition := range []any{
		struct {
			From string `json:"from" default:"2026-02-01"`
			To   string `json:"to" default:"2026-01-31" validate:"afterField:from"`
		}{},
		struct {
			To string `json:"to" default:"2026-01-31" validate:"afterField:missing"`
		}{},
		struct {
			From int    `json:"from"`
			To   string `json:"to" default:"2026-01-31" validate:"afterField:from"`
		}{},
		struct {
			From string `json:"from"`
			To   string `json:"to" default:"invalid" validate:"afterField:from"`
		}{},
		struct {
			From string `json:"from"`
			To   string `json:"to" default:"2026-01-31" validate:"after:from|beforeDate:2026-01-01"`
		}{},
		struct {
			Shadow string `json:"2026-01-01"`
			To     string `json:"to" default:"2026-01-31" validate:"before:2026-01-01"`
		}{},
		struct {
			Name  string `json:"name" default:"Ada" validate:"different:other"`
			Other string `json:"other" default:"Ada"`
		}{},
		struct {
			Name    string `json:"name" default:"Ada" validate:"confirm"`
			Confirm int    `json:"name_confirm"`
		}{},
		struct {
			Enabled bool   `json:"enabled" default:"true"`
			Name    string `json:"name" default:"" validate:"requireIf:enabled,true"`
		}{},
	} {
		if err := ValidateType(reflect.TypeOf(definition)); !errors.Is(err, ErrDefinition) {
			t.Errorf("未拒绝无效默认值 %T，%v", definition, err)
		}
	}
}
