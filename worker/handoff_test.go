package worker

import (
	"context"
	"crypto/rand"
	"net"
	"os"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/zhuhanxin0308/thinkgo/v3/process"
	"github.com/zhuhanxin0308/thinkgo/v3/queue"
	backend "github.com/zhuhanxin0308/thinkgo/v3/queue/asynq"
)

type blockingConsumer struct {
	exampleConsumer
	finish chan struct{}
}

func (b *blockingConsumer) Handle(ctx context.Context, t queue.Task) error {
	b.result <- string(t.Payload())
	select {
	case <-b.finish:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestQueuePauseAndResume(t *testing.T) {
	addr := os.Getenv("THINKGO_TEST_QUEUE_REDIS")
	if addr == "" {
		addr = miniredis.RunT(t).Addr()
	} else if host, _, err := net.SplitHostPort(addr); err != nil || host != "127.0.0.1" {
		t.Fatal("仅允许连接隔离的本机 Redis")
	}
	client := redis.NewClient(&redis.Options{Addr: addr})
	defer client.Close()
	producer, err := backend.NewProducerFromRedisClient(client)
	if err != nil {
		t.Fatal(err)
	}
	defer producer.Close()
	b := &blockingConsumer{exampleConsumer: exampleConsumer{result: make(chan string, 2)}, finish: make(chan struct{})}
	b.Queue = "handoff-" + rand.Text()
	c := Consumers(b)
	cfg := process.Config{}
	spec, err := c.Process(cfg, "think")
	if err != nil || !spec.Handoff {
		t.Fatal(spec, err)
	}
	l, err := c.queueLifecycle(client, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = l.Activate(); err != nil {
		t.Fatal(err)
	}
	enqueue := func(name string) {
		task, err := queue.NewTask("sample", []byte(name), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := producer.Enqueue(t.Context(), task, queue.EnqueueOptions{Queue: b.Queue}); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(name string) {
		select {
		case v := <-b.result:
			if v != name {
				t.Fatal(v)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("等待消费超时")
		}
	}
	enqueue("first")
	wait("first")
	if err := l.Pause(); err != nil {
		t.Fatal(err)
	}
	if l.Stats().Active != 1 {
		t.Fatal(l.Stats())
	}
	enqueue("second")
	select {
	case v := <-b.result:
		t.Fatal("暂停后仍在领取", v)
	case <-time.After(time.Second):
	}
	if err := l.Activate(); err != nil {
		t.Fatal(err)
	}
	wait("second")
	close(b.finish)
	if err := l.Pause(); err != nil {
		t.Fatal(err)
	}
	if err := l.Drain(); err != nil {
		t.Fatal(err)
	}
	if s := l.Stats(); s.Active != 0 || s.Succeeded != 2 || s.LastFinishedAt == nil {
		t.Fatal(s)
	}
}
