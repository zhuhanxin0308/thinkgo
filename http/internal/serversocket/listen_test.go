package serversocket_test

import (
	"errors"
	"net"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/http/internal/serversocket"
)

// Track every returned socket, including unexpected partial results on a failure.
func listen(t *testing.T, address string, opts serversocket.Options) (net.Listener, net.PacketConn, error) {
	t.Helper()
	tcp, udp, err := serversocket.Listen(address, opts)
	if tcp != nil {
		t.Cleanup(func() { _ = tcp.Close() })
	}
	if udp != nil {
		t.Cleanup(func() { _ = udp.Close() })
	}
	return tcp, udp, err
}

func requirePair(t *testing.T, address string, opts serversocket.Options) net.Listener {
	t.Helper()
	tcp, udp, err := listen(t, address, opts)
	if err != nil || tcp == nil || udp == nil {
		t.Fatalf("expected a TCP/UDP pair, got tcp=%v udp=%v err=%v", tcp, udp, err)
	}
	if tcp.Addr().String() != udp.LocalAddr().String() {
		t.Fatalf("mismatched socket addresses: tcp=%v udp=%v", tcp.Addr(), udp.LocalAddr())
	}
	return tcp
}

func requireBindError(t *testing.T, address string, opts serversocket.Options, network string) {
	t.Helper()
	tcp, udp, err := listen(t, address, opts)
	var opErr *net.OpError
	if tcp != nil || udp != nil || !errors.As(err, &opErr) || opErr.Op != "listen" || opErr.Net != network {
		t.Fatalf("expected only a %s listen error, got tcp=%v udp=%v err=%v", network, tcp, udp, err)
	}
}

func TestListenWithOccupiedUDP(t *testing.T) {
	const host = "127.0.0.1"
	dynamic := serversocket.Options{Host: host, HTTP3: true, DynamicPort: true}
	tcp := requirePair(t, net.JoinHostPort(host, "0"), dynamic)
	addr := tcp.Addr().String()
	// Stop only TCP. UDP stays owned by this test for every subtest.
	if err := tcp.Close(); err != nil {
		t.Fatal(err)
	}

	t.Run("fixed HTTP3 rolls back its TCP listener", func(t *testing.T) {
		requireBindError(t, addr, serversocket.Options{HTTP3: true}, "udp")
		// TCP-only must ignore the occupied UDP socket and be able to reclaim
		// exactly the address the failed pair just tried to bind.
		tcp, udp, err := listen(t, addr, serversocket.Options{})
		if err != nil || tcp == nil || udp != nil || tcp.Addr().String() != addr {
			t.Fatalf("TCP-only rebind of %s: tcp=%v udp=%v err=%v", addr, tcp, udp, err)
		}
	})

	t.Run("dynamic HTTP3 selects another pair", func(t *testing.T) {
		retry := requirePair(t, addr, dynamic)
		got := retry.Addr().(*net.TCPAddr)
		if retry.Addr().String() == addr || got.IP.String() != host || got.Port < 49152 {
			t.Fatalf("retry of %s did not acquire a new local dynamic port: %v", addr, got)
		}
	})
	t.Run("failed fallback reports its TCP error", func(t *testing.T) {
		// A malformed fallback host fails address parsing on every attempt,
		// without using DNS or relying on particular random ports being busy.
		opts := dynamic
		opts.Host = "]"
		requireBindError(t, addr, opts, "tcp")
	})
}

func TestListenDoesNotRetryTCPConflict(t *testing.T) {
	const host = "127.0.0.1"
	tcp, err := net.Listen("tcp4", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	requireBindError(t, tcp.Addr().String(), serversocket.Options{Host: host, HTTP3: true, DynamicPort: true}, "tcp")
}
