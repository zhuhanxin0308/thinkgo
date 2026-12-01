package context

import (
	"errors"
	"net/http/httptest"
	"testing"
)

// TestBuildApplicationPathSupportsRelativeBusinessPaths 验证业务代码可直接传入
// 相对资源路径，同时拒绝把绝对 URL 或协议相对 URL伪装成站内地址。
func TestBuildApplicationPathSupportsRelativeBusinessPaths(t *testing.T) {
	tests := []struct {
		name      string
		path      string
		expected  string
		wantError bool
	}{
		{name: "relative", path: "assets/app.css?version=1", expected: "/admin/assets/app.css?version=1"},
		{name: "already prefixed", path: "/admin/dashboard", expected: "/admin/dashboard"},
		{name: "absolute URL", path: "https://evil.example/app.css", wantError: true},
		{name: "protocol relative URL", path: "//evil.example/app.css", wantError: true},
		{name: "control character", path: "/asset\nname", wantError: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			actual, err := BuildApplicationPath("/admin", test.path)
			if test.wantError {
				if err == nil {
					t.Fatalf("非法路径必须失败: %q", actual)
				}
				return
			}
			if err != nil || actual != test.expected {
				t.Fatalf("应用路径错误: got=%q want=%q err=%v", actual, test.expected, err)
			}
		})
	}
}

// TestApplyApplicationContextPreservesURIContract 验证调用方传入的重写 URI 仍按原合同解析。
func TestApplyApplicationContextPreservesURIContract(t *testing.T) {
	for _, tc := range []struct {
		input, path string
	}{
		{"", "/"}, {"/reports/a%20b%3F", "/reports/a b?"}, {"/reports/a%2520b", "/reports/a%20b"},
		{"/reports/a%", ""}, {"/reports/a?format=csv", ""}, {"relative", ""},
	} {
		t.Run(tc.input, func(t *testing.T) {
			raw := httptest.NewRequest("GET", "/index/incoming?", nil)
			req, err := NewRequest(raw)
			if err != nil {
				t.Fatal(err)
			}
			application := NewApplicationContext("index", raw.URL.Path, tc.input, "/index", raw.Host, false)
			req.SetApplicationContext(application)
			err = req.ApplyApplicationContext()
			if tc.path == "" {
				if !errors.Is(err, ErrInvalidApplicationPath) || req.Raw() != raw {
					t.Fatalf("非法输入改变了请求: path=%q err=%v", req.Path(), err)
				}
				return
			}
			if err != nil || req.Path() != tc.path || req.Root() != "/index" || !req.Raw().URL.ForceQuery || application.RewrittenPath() != tc.input {
				t.Errorf("URI 路径不符: path=%q root=%q uri=%q err=%v", req.Path(), req.Root(), req.Raw().RequestURI, err)
			}
		})
	}
}

// TestApplyDecodedApplicationPathChecksBeforeMutation 验证结构化路径仍受切换校验，失败时原请求保持完整。
func TestApplyDecodedApplicationPathChecksBeforeMutation(t *testing.T) {
	for _, path := range []string{"relative", "/name\\tail", "/name\x00tail", "/name\ttail", "/name\x7ftail"} {
		t.Run(path, func(t *testing.T) {
			raw := httptest.NewRequest("GET", "/incoming?version=1", nil)
			req := MustNewRequest(raw)
			req.SetApplicationContext(NewApplicationContextFromURLPath("admin", raw.URL.Path, path, "/backend", "/backend", raw.Host, raw.Host, false))
			if err := req.ApplyApplicationContext(); !errors.Is(err, ErrInvalidApplicationPath) || req.Raw() != raw || req.Pathinfo() != "incoming" {
				t.Errorf("拒绝路径时改变了请求: uri=%q pathinfo=%q err=%v", req.Raw().RequestURI, req.Pathinfo(), err)
			}
		})
	}
}
