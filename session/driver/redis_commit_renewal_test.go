package driver

import (
	"context"
	"errors"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/zhuhanxin0308/thinkgo/v3/cookie"
	"github.com/zhuhanxin0308/thinkgo/v3/session"
)

// 仅延迟指定会话的首次提交，先让实际的续租周期经历一次 I/O 错误，再执行原子提交脚本。
func failRenewalBeforeCommit(driver *Redis, server *miniredis.Miniredis, id, mode string) (error, error) {
	renewErr := errors.New("续租连接断开")
	commitErr := errors.New("提交回执丢失")
	renewed := make(chan struct{})
	var commitOnce sync.Once
	lock := driver.lockKey(id)
	driver.client.AddHook(sessionCommandHook(func(ctx context.Context, cmd redis.Cmder, next redis.ProcessHook) error {
		args := cmd.Args()
		if cmd.Name() != "eval" || args[3] != lock {
			return next(ctx, cmd)
		}
		switch args[1] {
		case redisSessionRenewLuaScript:
			close(renewed)
			return renewErr
		case redisSessionWriteLuaScript, redisSessionDeleteLuaScript:
			commitOnce.Do(func() {
				<-renewed
				switch mode {
				case "所有者变化":
					_ = server.Set(lock, "another-owner")
				case "清理代际变化":
					_ = server.Set(driver.generationKey(), "next-generation")
				}
			})
			err := next(ctx, cmd)
			if mode == "回执丢失" && err == nil {
				return commitErr
			}
			return err
		default:
			return next(ctx, cmd)
		}
	}))
	return renewErr, commitErr
}

func TestRedisSessionCommitAfterRenewalFailure(t *testing.T) {
	for _, mode := range []string{"保存", "删除", "所有者变化", "清理代际变化", "回执丢失"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				driver, server := newSessionRedisClock(t)
				const id = "commit"
				const original, updated = `{"data":1}`, `{"data":2}`
				if err := driver.Write(id, original); err != nil {
					t.Fatal(err)
				}
				renewErr, commitErr := failRenewalBeforeCommit(driver, server, id, mode)
				start := time.Now()
				err := driver.Update(id, func(string, bool) (string, bool, error) { return updated, mode == "删除", nil })
				if time.Since(start) < redisSessionLockRenew {
					t.Fatal("尚未进入续租周期")
				}
				stored, _ := server.Get(driver.dataKey(id))
				switch mode {
				case "保存":
					if err != nil || stored != updated {
						t.Fatalf("已确认保存没有成功结算: %s, %v", stored, err)
					}
				case "删除":
					if err != nil || server.Exists(driver.dataKey(id)) {
						t.Fatalf("已确认删除没有成功结算: %v", err)
					}
				default:
					wantErr, wantData := ErrSessionLockLost, original
					if mode == "清理代际变化" {
						wantErr = ErrSessionCleared
					} else if mode == "回执丢失" {
						wantErr, wantData = commitErr, updated
					}
					if !errors.Is(err, wantErr) || !errors.Is(err, renewErr) || stored != wantData {
						t.Fatalf("拒绝或未知结果结算错误: %s, %v", stored, err)
					}
				}
			})
		})
	}
}

func TestRedisSessionRotationPublishesConfirmedRevocation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		driver, server := newSessionRedisClock(t)
		factory, err := cookie.NewCookie(nil)
		if err != nil {
			t.Fatal(err)
		}
		manager, err := session.NewSession(nil, driver, factory)
		if err != nil {
			t.Fatal(err)
		}
		recorder := httptest.NewRecorder()
		first, err := manager.NewRequestSession(httptest.NewRequest("GET", "/", nil), recorder)
		if err != nil {
			t.Fatal(err)
		}
		if err := first.Set("cart", "book"); err != nil {
			t.Fatal(err)
		}
		if err := first.Save(); err != nil {
			t.Fatal(err)
		}
		oldCookie := recorder.Result().Cookies()[0]
		request := httptest.NewRequest("POST", "/", nil)
		request.AddCookie(oldCookie)
		output := httptest.NewRecorder()
		current, err := manager.NewRequestSession(request, output)
		if err != nil {
			t.Fatal(err)
		}
		failRenewalBeforeCommit(driver, server, oldCookie.Value, "保存")
		if err := current.Regenerate(); err != nil {
			t.Fatalf("已确认撤销旧 ID 却拒绝轮换: %v", err)
		}
		if err := current.Save(); err != nil {
			t.Fatal(err)
		}
		nextCookie := output.Result().Cookies()[0]
		if oldCookie.Value == nextCookie.Value {
			t.Fatal("轮换后仍发布旧 ID")
		}
		for _, tc := range []struct {
			id   string
			want bool
		}{{oldCookie.Value, false}, {nextCookie.Value, true}} {
			restored, err := manager.NewRequestSessionWithIDAndSecure(httptest.NewRequest("GET", "/", nil), httptest.NewRecorder(), tc.id, false)
			if err != nil {
				t.Fatal(err)
			}
			value, found := restored.Get("cart")
			if found != tc.want || found && value != "book" {
				t.Fatalf("轮换后的会话数据错误: %v, %t", value, found)
			}
		}
	})
}
