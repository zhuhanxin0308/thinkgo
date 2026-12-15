package context

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestFormUsesConfiguredLimit 受限流只以应用设置为准，不能再受 ParseForm 默认值约束。
func TestFormUsesConfiguredLimit(t *testing.T) {
	const standardLimit = 10 << 20
	const limit = standardLimit + 1
	const prefix = "key=body&data="
	encoded := prefix + strings.Repeat("a", limit-len(prefix))
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			raw := httptest.NewRequest(method, "/?key=query", strings.NewReader(encoded))
			raw.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
			r := newRequestForTest(t, raw, WithMaxBodyBytes(limit))
			if err := r.Parse(); err != nil {
				t.Fatal(err)
			}
			if got := raw.Form["key"]; len(got) != 2 || got[0] != "body" || got[1] != "query" || len(r.Post("data")) != limit-len(prefix) {
				t.Fatalf("查询与正文合并错误 %v", got)
			}
			n, err := io.Copy(io.Discard, raw.Body)
			if err != nil || n != limit {
				t.Fatalf("正文回放长度 %d，错误 %v", n, err)
			}
		})
	}
	for _, tc := range []struct {
		body string
		want error
	}{
		{encoded + "a", ErrRequestBodyTooLarge}, {"name=%zz", ErrInvalidFormBody},
	} {
		raw := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
		raw.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if err := newRequestForTest(t, raw, WithMaxBodyBytes(limit)).Parse(); !errors.Is(err, tc.want) {
			t.Fatalf("期望 %v，实际 %v", tc.want, err)
		}
	}
}
