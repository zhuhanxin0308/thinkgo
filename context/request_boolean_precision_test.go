package context

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// TestParamBoolUsesExactNumbers 覆盖各来源的精确零一、临近小数、下溢及两种默认值。
func TestParamBoolUsesExactNumbers(t *testing.T) {
	for _, item := range []struct {
		literal  string
		accepted bool
		value    bool
	}{
		{"0", true, false}, {"-0", true, false}, {"0.0", true, false}, {"0e0", true, false},
		{"1", true, true}, {"1.0", true, true}, {"1e0", true, true}, {"1.000", true, true},
		{"0.999999999999999999999", false, false}, {"1.000000000000000000001", false, false},
		{"1e-325", false, false}, {"-1e-325", false, false}, {"0.5", false, false}, {"1e309", false, false},
	} {
		for _, source := range []string{"query", "json", "route"} {
			t.Run(source+"/"+item.literal, func(t *testing.T) {
				raw := httptest.NewRequest(http.MethodGet, "/", nil)
				if source == "query" {
					raw.URL.RawQuery = url.Values{"flag": {item.literal}}.Encode()
				} else if source == "json" {
					raw = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"flag":`+item.literal+`}`))
					raw.Header.Set("Content-Type", "application/json")
				}
				request := newRequestForTest(t, raw)
				if err := request.Parse(); err != nil {
					t.Fatal(err)
				}
				if source == "route" {
					request.SetRoute("flag", item.literal)
				}
				for _, fallback := range []bool{false, true} {
					want := fallback
					if item.accepted {
						want = item.value
					}
					if got := request.ParamBool("flag", fallback); got != want {
						t.Fatalf("精确数值被浮点舍入改变: default=%v got=%v want=%v", fallback, got, want)
					}
				}
			})
		}
	}
}
