// Package serversocket 负责绑定 HTTP 的 TCP 监听和可选的同地址 HTTP/3 UDP 监听。
package serversocket

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"net"
	"strconv"
)

// Options 指定传输协议及端口选择方式。Host 用于动态端口重试。
type Options struct {
	Host        string
	HTTP3       bool
	DynamicPort bool
}

// Listen 绑定 TCP 以及启用 HTTP/3 时的 UDP。动态模式下只在 UDP
// 绑定失败时重选 TCP/UDP 共用端口；固定端口不会重试。
func Listen(address string, options Options) (net.Listener, net.PacketConn, error) {
	tcp, udp, err := listenServerSockets(address, options.HTTP3)
	if err == nil || !options.HTTP3 || !options.DynamicPort {
		return tcp, udp, err
	}
	var listenErr *net.OpError
	if !errors.As(err, &listenErr) || listenErr.Net != "udp" {
		return nil, nil, err
	}
	return retryDynamicHTTP3Sockets(options.Host, err)
}

func listenServerSockets(address string, enableHTTP3 bool) (net.Listener, net.PacketConn, error) {
	tcp, err := net.Listen("tcp", address)
	if err != nil {
		return nil, nil, fmt.Errorf("HTTP 服务异常退出: TCP 监听失败: %w", err)
	}
	if !enableHTTP3 {
		return tcp, nil, nil
	}
	udp, err := net.ListenPacket("udp", tcp.Addr().String())
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("HTTP/3 服务异常退出: UDP 监听失败: %w", err), tcp.Close())
	}
	return tcp, udp, nil
}

// retryDynamicHTTP3Sockets 在系统分配的 TCP 端口无法绑定 UDP 时，从
// IANA 动态端口范围选取候选，避开两个协议连续分配到对方保留区间的情形。
func retryDynamicHTTP3Sockets(host string, lastErr error) (net.Listener, net.PacketConn, error) {
	const (
		firstDynamicPort = 49152
		lastDynamicPort  = 65535
		maxAttempts      = 16
	)
	portCount := big.NewInt(lastDynamicPort - firstDynamicPort + 1)
	for range maxAttempts {
		offset, err := rand.Int(rand.Reader, portCount)
		if err != nil {
			return nil, nil, errors.Join(lastErr, fmt.Errorf("选择 HTTP/3 动态端口失败: %w", err))
		}
		port := firstDynamicPort + int(offset.Int64())
		tcp, udp, err := listenServerSockets(net.JoinHostPort(host, strconv.Itoa(port)), true)
		if err == nil {
			return tcp, udp, nil
		}
		lastErr = err
	}
	return nil, nil, lastErr
}
