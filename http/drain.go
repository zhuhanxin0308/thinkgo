package http

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"sync"
)

type drainKey struct{}
type drainGroup struct {
	mu     sync.Mutex
	signal chan struct{}
	active sync.WaitGroup
}

// DrainSignal 在监听宿主停止接流时关闭。应用负责协议通知和关闭已接管连接。
// 未绑定监听宿主时返回 nil，可直接用于 select。
func DrainSignal(ctx context.Context) <-chan struct{} {
	g, _ := ctx.Value(drainKey{}).(*drainGroup)
	if g == nil {
		return nil
	}
	return g.signal
}

func (g *drainGroup) begin() {
	g.mu.Lock()
	close(g.signal)
	g.mu.Unlock()
}

type ownedConn struct {
	net.Conn
	release func()
}

func (c *ownedConn) Close() error {
	defer c.release()
	return c.Conn.Close()
}

// 与 begin 共用一把锁，确保排空开始后不能增加等待计数。
func (g *drainGroup) hijack(h http.Hijacker) (net.Conn, *bufio.ReadWriter, error) {
	if g == nil {
		return h.Hijack()
	}
	g.mu.Lock()
	select {
	case <-g.signal:
		g.mu.Unlock()
		return nil, nil, http.ErrServerClosed
	default:
		g.active.Add(1)
	}
	g.mu.Unlock()
	conn, rw, err := h.Hijack()
	if err != nil {
		g.active.Done()
		return nil, nil, err
	}
	return &ownedConn{conn, sync.OnceFunc(g.active.Done)}, rw, nil
}
