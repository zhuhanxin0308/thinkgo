package http

import (
	"encoding/pem"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
)

func TestLocalReadinessURL(t *testing.T) {
	const addr = "127.0.0.2:8443" // 本机回环地址，不在测试证书的 IP 列表中。
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	for _, tc := range []struct {
		name, config, want string
	}{
		{"域名与实际端口", `{"domain":"https://desk.example.com:443/path","tls":{"enable":true}}`, "https://desk.example.com:8443"},
		{"仅有通配白名单", `{"allowed_hosts":["*.example.com"],"tls":{"enable":true}}`, "https://readiness.example.com:8443"},
		{"仅有证书", `{"tls":{"enable":true}}`, "https://example.com:8443"},
		{"拒绝无关域名", `{"domain":"https://other.test","allowed_hosts":["desk.example.com"],"tls":{"enable":true}}`, "https://desk.example.com:8443"},
		{"匹配多个候选", `{"allowed_hosts":["localhost","desk.example.com"],"tls":{"enable":true}}`, "https://desk.example.com:8443"},
		{"不改变指定身份", `{"domain":"https://other.test","tls":{"enable":true}}`, "https://other.test:8443"},
		{"禁止从 URL 取用户信息", `{"domain":"https://user:pass@other.test","tls":{"enable":true}}`, "https://example.com:8443"},
		{"普通主机白名单", `{"allowed_hosts":["*.example.com"]}`, "http://readiness.example.com:8443"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeNativeHTTPConfig(t, root, `{"app_env":"test","server":`+tc.config+`}`)
			if err := os.MkdirAll(filepath.Join(root, "runtime"), 0700); err != nil {
				t.Fatal(err)
			}
			cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
			if err := os.WriteFile(filepath.Join(root, "runtime", "cert.pem"), cert, 0600); err != nil {
				t.Fatal(err)
			}
			app, err := framework.BuildConsoleApp(root)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = app.Close() })
			if _, err := LocalReadinessURL(app, "invalid"); err == nil {
				t.Fatal("非法监听地址被接受")
			}
			got, err := LocalReadinessURL(app, addr)
			if err != nil || got != tc.want+framework.OperationalReadinessPath {
				t.Fatalf("就绪地址与宿主不一致 %q %v", got, err)
			}
		})
	}
	if _, err := LocalReadinessURL(nil, addr); err == nil {
		t.Fatal("空应用不应产生就绪探针")
	}
}
