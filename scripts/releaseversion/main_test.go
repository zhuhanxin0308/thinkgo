package main

import (
	"bytes"
	"strings"
	"testing"
)

// 发布校验只信任包级显式版本声明，注释、样例与函数局部声明均不能代替它。
func TestPackageVersionSource(t *testing.T) {
	for _, test := range []struct{ source, value, failure string }{
		{"const Number = \"3.12.0\"", "3.12.0", ""},
		{"const ( Mode, Number string = \"go\", `3.12.0` )", "3.12.0", ""},
		{"var Number = \"3.12.0\"\nfunc f() { const Number = \"3.12.0\" }", "", "found 0"},
		{"const Number = \"3.0.6\"\nconst Number = \"3.12.0\"", "", "found 2"},
		{"const ( first = \"3.12.0\"; Number )", "", "explicit string literal"},
		{"const Number = 123", "", "explicit string literal"},
		{"const (", "", "expected"},
	} {
		var out, diagnostics bytes.Buffer
		code := run(strings.NewReader("package version\n"+test.source), &out, &diagnostics)
		if test.failure == "" {
			if code != 0 || out.String() != test.value || diagnostics.Len() != 0 {
				t.Errorf("有效源码未精确返回版本：%q, %q", out.String(), diagnostics.String())
			}
		} else if code == 0 || out.Len() != 0 || !strings.Contains(diagnostics.String(), test.failure) {
			t.Errorf("错误原因不符：源码 %s，退出 %d，诊断 %q", test.source, code, diagnostics.String())
		}
	}
}
