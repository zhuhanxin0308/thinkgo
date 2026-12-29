package worker

import (
	"context"
	"errors"
	"github.com/redis/go-redis/v9"
	"github.com/zhuhanxin0308/thinkgo/v3/process"
	"net/http"
	"sync"
	"time"
)

type counters struct {
	mu      sync.Mutex
	current process.Metrics
}

func (c *counters) start() {
	c.mu.Lock()
	c.current.Active++
	c.mu.Unlock()
}
func (c *counters) finish(err error) {
	now := time.Now().UnixMilli()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.current.Active--
	c.current.LastFinishedAt = &now
	if err == nil {
		c.current.Succeeded++
		return
	}
	c.current.Failed++
	if errors.Is(err, context.DeadlineExceeded) {
		c.current.TimedOut++
	}
}
func (c *counters) snapshot() process.Metrics {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current
}

func (c *Command) check(ctx context.Context, client redis.UniversalClient) error {
	for _, app := range c.owners {
		if app.Health() == nil || app.Health().Readiness(ctx).HTTPStatus() != http.StatusOK {
			return errors.New("任务所属应用尚未就绪")
		}
	}
	if client != nil {
		return client.Ping(ctx).Err()
	}
	return ctx.Err()
}
