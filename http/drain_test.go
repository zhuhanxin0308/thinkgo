package http

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/operational"
)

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
