package exception

import (
	"net"
	"net/http"
	"strconv"
	"strings"
)

// CanExposeDebugPage 判断请求是否允许接收调试信息。连接地址和 Host 必须同时指向本机，
// 并排除代理头显示为远程或未知客户端的请求；不使用可伪造的客户端 IP 代替连接地址。
func CanExposeDebugPage(r *http.Request) bool {
	return canExposeDebugPage(r)
}

// 只接受 localhost 及回环字面量，不做 DNS 查询。网络代理也可能重写 Host，
// 因此公开部署仍须关闭调试，不能将 Host 当作用户身份。
func localDebugHost(authority string) bool {
	host := authority
	bracketed := strings.HasPrefix(authority, "[")
	if bracketed && strings.HasSuffix(authority, "]") {
		host = authority[1 : len(authority)-1]
	} else if strings.Contains(authority, ":") {
		name, port, err := net.SplitHostPort(authority)
		if err != nil {
			return false
		}
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil || number == 0 {
			return false
		}
		host = name
	}
	if bracketed != strings.Contains(host, ":") {
		return false
	}
	if strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
		return true
	}
	return net.ParseIP(host).IsLoopback()
}
