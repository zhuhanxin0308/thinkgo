package driver

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// 服务端已经执行首次获取命令，仅丢弃该次回执，驱动保留生产默认的自动重试。
type reviewLostLockReply struct {
	net.Conn
	dropped *atomic.Bool
	lose    atomic.Bool
}

func (c *reviewLostLockReply) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("\r\nreview:lock:cart\r\n")) && bytes.Contains(p, []byte("\r\nnx\r\n")) {
		c.lose.Store(true)
	}
	return c.Conn.Write(p)
}

func (c *reviewLostLockReply) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.lose.Swap(false) && c.dropped.CompareAndSwap(false, true) {
		return 0, io.ErrUnexpectedEOF
	}
	return n, err
}

func TestReviewRetriedAcquisitionReleasesOwnSessionLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := miniredis.NewMiniRedis()
		t.Cleanup(server.Close)
		var dropped atomic.Bool
		client := redis.NewClient(&redis.Options{
			Addr: "127.0.0.1:6379",
			Dialer: func(context.Context, string, string) (net.Conn, error) {
				conn, err := server.Dial()
				return &reviewLostLockReply{Conn: conn, dropped: &dropped}, err
			},
			MinRetryBackoff: time.Millisecond,
			MaxRetryBackoff: time.Millisecond,
		})
		t.Cleanup(func() { _ = client.Close() })
		driver := &Redis{client: client, prefix: "review:", timeout: maxRedisSessionTimeout}
		parent, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		client.AddHook(sessionCommandHook(func(ctx context.Context, cmd redis.Cmder, next redis.ProcessHook) error {
			err := next(ctx, cmd)
			if cmd.Name() == "set" {
				if !cmd.(*redis.BoolCmd).Val() && err == nil && dropped.Load() {
					cancel()
				}
			}
			return err
		}))
		err := driver.UpdateContext(parent, "cart", func(string, bool) (string, bool, error) { return "{}", false, nil })
		synctest.Wait()
		if !dropped.Load() {
			t.Fatal("未发生预期的首次回执丢失")
		}
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("异常错误身份: %v", err)
		}
		if server.Exists(driver.lockKey("cart")) {
			t.Fatalf("请求已结束后自身锁仍然存在: %v", err)
		}
	})
}
