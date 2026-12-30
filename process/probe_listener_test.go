package process

import (
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
)

func TestListenerTLSProbe(t *testing.T) {
	const (
		rootsEnv = "THINKGO_TEST_PROBE_ROOTS" // 仅在独立测试进程中指定信任根。
		name     = "ready.example.com"        // httptest 证书的单层通配符覆盖此名称。
	)
	mode := os.Getenv(rootsEnv)
	if mode == "" {
		// 每个进程只能设置一次备用根，不能改变同一测试包内其他用例的信任关系。
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		for _, roots := range []string{"trusted", "untrusted"} {
			t.Run(roots, func(t *testing.T) {
				cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestListenerTLSProbe$")
				cmd.Env = append(os.Environ(), rootsEnv+"="+roots, "GODEBUG=x509usefallbackroots=1")
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("探针验证失败 %v\n%s", err, out)
				}
			})
		}
		return
	}

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("本机探针经过了代理")
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxy.Close()
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	var ready, redirected atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil || host != name || r.TLS.ServerName != name {
			t.Errorf("主机名不匹配 Host=%q SNI=%q", r.Host, r.TLS.ServerName)
		}
		if r.URL.Path == "/redirect" {
			redirected.Store(true)
			http.Redirect(w, r, "/ready", http.StatusFound)
			return
		}
		if ready.Swap(true) {
			t.Error("探针跟随了跳转")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	roots := x509.NewCertPool()
	if mode == "trusted" {
		roots.AddCert(server.Certificate())
	}
	x509.SetFallbackRoots(roots)
	address := server.Listener.Addr().String()
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	check := func(host, path string) error {
		p := Probe{Type: "http", Target: "https://" + net.JoinHostPort(host, port) + path, DialAddress: address}
		return p.check(t.Context())
	}
	err = check(name, "/ready")
	if mode == "untrusted" {
		var unknown x509.UnknownAuthorityError
		if !errors.As(err, &unknown) || ready.Load() {
			t.Fatal("未拒绝不受信任的证书", err)
		}
		return
	}
	if err != nil || !ready.Load() {
		t.Fatal("未按目标域名验证本机监听", err)
	}
	var mismatch x509.HostnameError
	if err := check("nested."+name, "/ready"); !errors.As(err, &mismatch) {
		t.Fatal("通配符证书不能覆盖多层子域名", err)
	}
	if err := check(name, "/redirect"); err == nil || !redirected.Load() {
		t.Fatal("跳转响应不得判定为就绪", err)
	}
}
