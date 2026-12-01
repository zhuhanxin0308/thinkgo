package driver

import (
	"context"
	"errors"
	"net"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type sessionCommandHook func(context.Context, redis.Cmder, redis.ProcessHook) error

func (hook sessionCommandHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (hook sessionCommandHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (hook sessionCommandHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error { return hook(ctx, cmd, next) }
}

// 通过内存连接执行 Redis 命令及完整 Lua 脚本，让生产期限与续租定时器使用同一个虚拟时钟。
func newSessionRedisClock(t *testing.T) (*Redis, *miniredis.Miniredis) {
	t.Helper()
	server := miniredis.NewMiniRedis()
	t.Cleanup(server.Close)
	client := redis.NewClient(&redis.Options{
		Addr:                  net.JoinHostPort(defaultRedisSessionHost, strconv.Itoa(defaultRedisSessionPort)),
		Dialer:                func(context.Context, string, string) (net.Conn, error) { return server.Dial() },
		ContextTimeoutEnabled: true,
		ReadTimeout:           maxRedisSessionTimeout,
		WriteTimeout:          maxRedisSessionTimeout,
		MaxRetries:            -1,
	})
	driver := &Redis{client: client, prefix: "clock:", timeout: maxRedisSessionTimeout}
	t.Cleanup(func() { _ = driver.Close() })
	return driver, server
}

func TestRedisSessionAcquisitionUsesOneBudget(t *testing.T) {
	for _, mode := range []string{"迟到成功", "结果不确定", "退避越界", "父请求截止", "读取代际耗时"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				driver, server := newSessionRedisClock(t)
				const id = "budget"
				parent := t.Context()
				budget := redisSessionLockWait
				wantErr := ErrSessionLockTimeout
				if mode == "父请求截止" {
					budget /= 2
					var cancel context.CancelFunc
					parent, cancel = context.WithTimeout(parent, budget)
					defer cancel()
					wantErr = context.DeadlineExceeded
				}
				start := time.Now()
				attempts, called := 0, false
				var lockDeadline time.Time
				uncertain := errors.New("取得锁后连接断开")
				driver.client.AddHook(sessionCommandHook(func(ctx context.Context, cmd redis.Cmder, next redis.ProcessHook) error {
					if mode == "读取代际耗时" && cmd.Name() == "eval" && cmd.Args()[1] == redisSessionReadGenerationScript {
						err := next(ctx, cmd)
						time.Sleep(budget + time.Millisecond)
						return err
					}
					if cmd.Name() != "set" {
						return next(ctx, cmd)
					}
					attempts++
					lockDeadline, _ = ctx.Deadline()
					if mode == "退避越界" && attempts == 1 {
						time.Sleep(budget - redisSessionLockRetry/2)
						cmd.(*redis.BoolCmd).SetVal(false)
						return nil
					}
					err := next(ctx, cmd)
					time.Sleep(budget + time.Millisecond)
					if mode == "结果不确定" {
						return uncertain
					}
					return err
				}))
				err := driver.UpdateContext(parent, id, func(string, bool) (string, bool, error) {
					called = true
					return "{}", false, nil
				})
				synctest.Wait()
				wantAttempts := 1
				if mode == "读取代际耗时" {
					wantAttempts = 0
				}
				if called || !errors.Is(err, wantErr) || attempts != wantAttempts || server.Exists(driver.lockKey(id)) {
					t.Fatalf("越界操作错误：回调 %t，尝试 %d，遗留锁 %t，错误 %v", called, attempts, server.Exists(driver.lockKey(id)), err)
				}
				if attempts > 0 && !lockDeadline.Equal(start.Add(budget)) {
					t.Fatalf("命令截止 %s，获取截止 %s", lockDeadline, start.Add(budget))
				}
				if mode == "结果不确定" && !errors.Is(err, uncertain) {
					t.Fatal("丢失命令结果不确定的原始错误")
				}
			})
		})
	}
}

// 已确认迟到的锁需要异步核对释放；即便清理命令阻塞，调用方也应及时收到超时，且后继 owner 保持有效。
func TestRedisLateSessionLockReleaseDoesNotExtendBudgetOrDeleteSuccessor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		driver, server := newSessionRedisClock(t)
		const id, successor = "cleanup", "successor"
		releaseStarted, allowRelease := make(chan struct{}), make(chan struct{})
		driver.client.AddHook(sessionCommandHook(func(ctx context.Context, cmd redis.Cmder, next redis.ProcessHook) error {
			if cmd.Name() == "set" {
				err := next(ctx, cmd)
				time.Sleep(redisSessionLockWait + time.Millisecond)
				return err
			}
			if cmd.Name() == "eval" && cmd.Args()[1] == redisSessionReleaseLuaScript {
				close(releaseStarted)
				<-allowRelease
			}
			return next(ctx, cmd)
		}))
		done := make(chan struct{})
		var result error
		go func() {
			defer close(done)
			result = driver.Delete(id)
		}()
		<-releaseStarted
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Error("调用方仍在等待迟到锁的清理")
		}
		if err := server.Set(driver.lockKey(id), successor); err != nil {
			t.Error(err)
		}
		close(allowRelease)
		<-done
		synctest.Wait()
		owner, err := server.Get(driver.lockKey(id))
		if err != nil || owner != successor || !errors.Is(result, ErrSessionLockTimeout) {
			t.Fatalf("清理不应影响后继所有者：%q, %v, %v", owner, err, result)
		}
	})
}
