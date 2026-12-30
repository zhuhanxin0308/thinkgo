package schedule

import (
	"context"
	"net"
	"os"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// TestRedisHandoff 在显式提供的独立回环 Redis 中验证两个调度器的主租约交接。
// 每次使用不同命名空间，只清理本次创建的键。
func TestRedisHandoff(t *testing.T) {
	address := os.Getenv("THINKGO_TEST_SCHEDULE_REDIS")
	if address == "" {
		t.Skip("未指定独立调度测试 Redis")
	}
	if host, _, err := net.SplitHostPort(address); err != nil || host != "127.0.0.1" {
		t.Fatal("只接受回环测试地址")
	}
	const jobName = "handoff" // 本次测试的唯一计划名。
	namespace := "test-" + token()
	a := redis.NewClient(&redis.Options{Addr: address})
	defer a.Close()
	b := redis.NewClient(&redis.Options{Addr: address})
	defer b.Close()
	first, err := NewCluster(a, namespace)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewCluster(b, namespace)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*leaderTTL)
	defer cancel()
	defer func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), redisTimeout)
		defer stop()
		if err := a.Del(cleanup, first.prefix+"leader", first.prefix+"last:"+jobName, first.prefix+"run:"+jobName).Err(); err != nil {
			t.Error(err)
		}
	}()
	if ok, err := first.lead(ctx); err != nil || !ok {
		t.Fatal("主实例获取租约失败", err)
	}
	if ok, err := second.lead(ctx); err != nil || ok {
		t.Fatal("出现双主", err)
	}
	slot := time.Now().UTC().Truncate(resolution)
	if ok, err := first.claim(ctx, jobName, slot, ""); err != nil || !ok {
		t.Fatal("首次触发失败", err)
	}
	// 第一台实例不再续约。第二台实例只能在 Redis 确认主租约过期后接管。
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			t.Fatal("未能接管")
		case <-ticker.C:
			ok, err := second.lead(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				continue
			}
		}
		break
	}
	if ok, err := second.claim(ctx, jobName, slot, ""); err != nil || ok {
		t.Fatal("接管后重复执行", err)
	}
	now := time.Now().UTC().Truncate(resolution)
	if ok, err := first.claim(ctx, jobName, now, ""); err != nil || ok {
		t.Fatal("原主重复投递", err)
	}
	if ok, err := second.claim(ctx, jobName, now, ""); err != nil || !ok {
		t.Fatal("新主未触发当前时间点", err)
	}
}
