package http

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/operational"
)

func TestDrainWaitsForUpgradedConnection(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": false})
	notice := make(chan struct{})
	opened := make(chan struct{})
	_, err := mustHTTPRoute(t, app).Get("/upgrade", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		signal := DrainSignal(r.Context())
		go func() {
			defer conn.Close()
			select {
			case <-signal:
				close(notice)
			case <-time.After(5 * time.Second):
				return
			}
			var next [1]byte
			_, _ = conn.Read(next[:])
		}()
		close(opened)
	}))
	if err != nil {
		t.Fatal(err)
	}
	h := newTestHTTPHandler(t, app)
	if err := h.ensureInitialized(); err != nil {
		t.Fatal(err)
	}
	cfg := h.srvConf
	cfg.Host = "127.0.0.1"
	cfg.Port = 0
	cfg.ShutdownTimeout = 100 * time.Millisecond
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(context.Canceled)
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() { done <- runHTTPServersContext(ctx, h, cfg, nil, func(addr string) { ready <- addr }) }()
	var addr string
	select {
	case addr = <-ready:
	case err := <-done:
		t.Fatal(err)
	}
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err = fmt.Fprintf(c, "GET /upgrade HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n", addr); err != nil {
		t.Fatal(err)
	}
	select {
	case <-opened:
	case <-time.After(3 * time.Second):
		t.Fatal("连接未升级")
	}
	cancel(operational.ErrDrain)
	select {
	case <-notice:
	case <-time.After(time.Second):
		t.Fatal("没有收到重连通知")
	}
	select {
	case <-done:
		t.Fatal("应用仍持有升级连接，服务提前退出")
	case <-time.After(3 * cfg.ShutdownTimeout):
	}
	c.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("连接结束后未退出")
	}
}

func TestDrainAllowsActiveResponsePastShutdownTimeout(t *testing.T) {
	h := newTestHTTPHandler(t, newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": false}))
	if err := h.ensureInitialized(); err != nil {
		t.Fatal(err)
	}
	cfg := h.srvConf
	cfg.Host = "127.0.0.1"
	cfg.Port = 0
	cfg.ShutdownTimeout = 100 * time.Millisecond
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(context.Canceled)
	ready := make(chan string, 1)
	started, finish := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- runHTTPServersContext(ctx, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-finish
			_, _ = io.WriteString(w, "done")
		}), cfg, nil, func(addr string) { ready <- addr })
	}()
	var address string
	select {
	case address = <-ready:
	case err := <-done:
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		client := http.Client{Timeout: 5 * time.Second}
		res, err := client.Get("http://" + address + "/")
		if err == nil {
			defer res.Body.Close()
			body, readErr := io.ReadAll(res.Body)
			if readErr != nil || string(body) != "done" {
				err = errors.New("未收到完整响应")
			}
		}
		result <- err
	}()
	select {
	case <-started:
	case err := <-result:
		t.Fatal(err)
	}
	cancel(operational.ErrDrain)
	time.Sleep(3 * cfg.ShutdownTimeout)
	close(finish)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
