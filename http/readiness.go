package http

import (
	"crypto/x509"
	"encoding/pem"
	"io"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/httplistener"
)

// LocalReadinessURL 选择宿主允许的请求身份，调用方必须单独拨入 listener 指定的本地监听器。
func LocalReadinessURL(app *framework.App, listener string) (string, error) {
	raw, err := httplistener.HostApplicationConfig(app)
	if err != nil {
		return "", err
	}
	host, port, err := net.SplitHostPort(listener)
	if err != nil {
		return "", err
	}
	// run 已校验命令行地址，子进程启动时才覆盖原配置。这里不修改宿主快照。
	project, err := strictConfigMap(raw, "app")
	if err != nil {
		return "", err
	}
	values, err := strictConfigMap(project["server"], "app.server")
	if err != nil {
		return "", err
	}
	server := make(map[string]any, len(values)+2)
	maps.Copy(server, values)
	server["host"], server["port"] = host, port
	cfg, _, err := parseHTTPApplicationConfigAtPath(map[string]any{"server": server}, app.BasePath)
	if err != nil {
		return "", err
	}
	scheme := "http"
	if cfg.EnableTLS {
		scheme = "https"
	}
	target := url.URL{Scheme: scheme, Host: net.JoinHostPort(cfg.readinessHost(host), port), Path: framework.OperationalReadinessPath}
	return target.String(), nil
}

func (s *serverConf) readinessHost(listener string) string {
	if u, err := url.Parse(strings.TrimSpace(s.Domain)); err == nil && u.User == nil && (u.Scheme == "https" || u.Scheme == "http") {
		if name := normalizeHTTPHost(u.Host); s.allowsHost(name) {
			return name
		}
	}
	var leaf *x509.Certificate
	if s.EnableTLS {
		leaf = listenerCertificate(s.CertFile)
	}
	for _, name := range s.AllowedHosts {
		if !strings.Contains(name, "*") && (leaf == nil || leaf.VerifyHostname(name) == nil) {
			return name
		}
	}
	if s.allowsHost(listener) && (leaf == nil || leaf.VerifyHostname(listener) == nil) {
		return listener
	}
	names := s.AllowedHosts
	if leaf != nil {
		names = leaf.DNSNames
	}
	for _, name := range names {
		// 探针只需要一个具体主机名，不能把通配符直接用作 SNI。
		name = normalizeHTTPHost(strings.Replace(name, "*.", "readiness.", 1))
		if s.allowsHost(name) {
			return name
		}
	}
	return listener
}

// 仅读取本地公钥证书的名称提示。证书链和名称仍由每次 HTTPS 握手按系统信任根验证。
func listenerCertificate(path string) *x509.Certificate {
	const limit = 4 << 20 // 读取证书链的字节上限，与部署检查一致。
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil
	}
	file, err := os.OpenInRoot(filepath.Dir(path), filepath.Base(path))
	if err != nil {
		return nil
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, limit))
	if err != nil {
		return nil
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil
	}
	leaf, _ := x509.ParseCertificate(block.Bytes)
	return leaf
}
