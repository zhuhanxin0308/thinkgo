package asynq

import (
	"context"
	"errors"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	backend "github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
	"github.com/zhuhanxin0308/thinkgo/v3/queue"
)

// 使用真实 Asynq 存储和转发器，直接观察截止前后的队列状态，暂停消费以避免 handler 时序影响结果。
func TestProducerSchedulesNoEarlierThanProcessAt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := miniredis.NewMiniRedis()
		t.Cleanup(server.Close)
		client := redis.NewClient(&redis.Options{
			Addr: "127.0.0.1:6379", Dialer: func(context.Context, string, string) (net.Conn, error) { return server.Dial() },
		})
		t.Cleanup(func() { _ = client.Close() })
		producer, err := NewProducerFromRedisClient(client)
		if err != nil {
			t.Fatal(err)
		}
		inspector := backend.NewInspectorFromRedisClient(client)
		const q = "future"
		start := time.Now()
		// 过去的原始时间不能因向上取整变成合法的未来计划。
		time.Sleep(time.Millisecond)
		task, err := queue.NewTask("past", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		signing, _ := integrityPolicies(t, &integrityTestStore{})
		for _, policy := range []*SigningPolicy{nil, signing} {
			submitter := &Producer{client: producer.client, signing: policy}
			if _, err := submitter.Enqueue(t.Context(), task, queue.EnqueueOptions{ProcessAt: start.Add(time.Microsecond)}); !errors.Is(err, queue.ErrInvalidOptions) {
				t.Fatalf("原始时间已经过期，实际 %v", err)
			}
			if _, err := submitter.Enqueue(t.Context(), queue.Task{}, queue.EnqueueOptions{MaxRetry: -1}); !errors.Is(err, queue.ErrInvalidTask) {
				t.Fatalf("零值任务的错误应优先于无效选项: %v", err)
			}
		}
		second := start.Add(5 * time.Second)
		fraction := second.Add(900 * time.Millisecond)
		var fractionalIDs []string
		for _, unique := range []time.Duration{0, time.Minute} {
			for _, at := range []time.Time{fraction, second, {}} {
				task, err := queue.NewTask("calendar", []byte(at.String()), nil)
				if err != nil {
					t.Fatal(err)
				}
				info, err := producer.Enqueue(t.Context(), task, queue.EnqueueOptions{Queue: q, ProcessAt: at, UniqueFor: unique})
				if err != nil {
					t.Fatal(err)
				}
				stored, err := inspector.GetTaskInfo(q, info.ID)
				if err != nil {
					t.Fatal(err)
				}
				switch at {
				case fraction:
					fractionalIDs = append(fractionalIDs, info.ID)
					if !stored.NextProcessAt.Equal(second.Add(time.Second)) {
						t.Errorf("小数秒计划提前: %s", stored.NextProcessAt)
					}
				case second:
					if !stored.NextProcessAt.Equal(second) {
						t.Errorf("整数秒计划变化: %s", stored.NextProcessAt)
					}
				default:
					if stored.State != backend.TaskStatePending {
						t.Errorf("无计划任务未立即入队: %s", stored.State)
					}
				}
			}
		}
		if err := inspector.PauseQueue(q); err != nil {
			t.Fatal(err)
		}
		worker := backend.NewServerFromRedisClient(client, backend.Config{
			Concurrency: 1, Queues: map[string]int{q: 1}, DelayedTaskCheckInterval: time.Second,
		})
		if err := worker.Start(backend.HandlerFunc(func(context.Context, *backend.Task) error { return nil })); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(worker.Shutdown)
		for _, tc := range []struct {
			at    time.Time
			state backend.TaskState
		}{{second.Add(time.Second / 2), backend.TaskStateScheduled}, {second.Add(2 * time.Second), backend.TaskStatePending}} {
			time.Sleep(time.Until(tc.at))
			synctest.Wait()
			for _, id := range fractionalIDs {
				stored, err := inspector.GetTaskInfo(q, id)
				if err != nil || stored.State != tc.state {
					t.Fatalf("转发时机错误: 应为 %s，实际 %v, %v", tc.state, stored, err)
				}
			}
		}
	})
}

// 通过生产者和周期调度器的公开入口衡量签名构造；取消投递和无效 Cron 让多轮测量无需持久化大对象。
func BenchmarkSignedQueueMaximumPayload(b *testing.B) {
	policy, err := NewSigningPolicy(SigningConfig{KeyID: "test", Audience: "queue", Key: make([]byte, 32), ValidFor: time.Hour})
	if err != nil {
		b.Fatal(err)
	}
	task, err := queue.NewTask("payload", make([]byte, queue.MaximumPayloadBytes), map[string]string{"trace": "sample"})
	if err != nil {
		b.Fatal(err)
	}
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:6379"})
	b.Cleanup(func() { _ = client.Close() })
	producer, err := NewSignedProducerFromRedisClient(client, policy)
	if err != nil {
		b.Fatal(err)
	}
	scheduler, err := NewSignedSchedulerFromRedisClient(client, time.UTC, policy)
	if err != nil {
		b.Fatal(err)
	}
	ctx, cancel := context.WithCancel(b.Context())
	cancel()
	b.Run("生产者", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := producer.Enqueue(ctx, task, queue.EnqueueOptions{}); !errors.Is(err, context.Canceled) {
				b.Fatal(err)
			}
		}
	})
	b.Run("周期调度", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := scheduler.Register("invalid", task, queue.EnqueueOptions{}); !errors.Is(err, queue.ErrInvalidOptions) {
				b.Fatal(err)
			}
		}
	})
}
