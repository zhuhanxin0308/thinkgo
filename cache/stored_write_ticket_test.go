package cache

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestReplacementRejectsStoredTicket(t *testing.T) {
	for name, factory := range batchRollbackBackends() {
		t.Run(name, func(t *testing.T) {
			assertReplacementRejectsStoredTicket(t, factory(t))
		})
	}
}

func assertReplacementRejectsStoredTicket(t *testing.T, backend Driver) {
	t.Helper()
	manager := NewCache(nil, backend)
	for _, operation := range []string{"set", "tagged", "remember", "guarded", "batch"} {
		t.Run(operation, func(t *testing.T) {
			key := "z-retained:" + operation
			other := "a-legacy:" + operation
			var expiry time.Time
			// 通过真实写入创建信封，再只移除序列键，保留旧值和绝对到期时间。
			install := func() {
				t.Helper()
				if err := backend.Delete(manager.fenceSequenceKey()); err != nil {
					t.Fatal(err)
				}
				if err := manager.Set(key, "原值", time.Minute); err != nil {
					t.Fatal(err)
				}
				expiry = readBatchTestExpiry(t, backend, key)
				if err := backend.Delete(manager.fenceSequenceKey()); err != nil {
					t.Fatal(err)
				}
			}
			load := func() (interface{}, error) {
				// 两次未命中后，另一个写者在加载回调执行期间提交并丢失序列键。
				install()
				return "新值", nil
			}
			var err error
			switch operation {
			case "remember":
				_, err = manager.Remember(key, 0, load)
			case "guarded":
				_, err = manager.RememberWithLock(key, 0, time.Minute, load)
			case "set":
				install()
				err = manager.Set(key, "新值", 0)
			case "tagged":
				install()
				tagged := flushTestTags(t, manager, "新标签")
				err = tagged.Set(key, "新值", 0)
				if tags, readErr := manager.reverseTagsLockedContext(t.Context(), backend, key); readErr != nil || len(tags) != 0 {
					t.Errorf("被拒绝的写入留下了标签：%v %v", tags, readErr)
				}
			case "batch":
				install()
				if err := backend.Set(other, "无关值", 0); err != nil {
					t.Fatal(err)
				}
				err = manager.SetMany(map[string]interface{}{other: "批次值", key: "新值"}, 0)
				if got, found, getErr := backend.Get(other); getErr != nil || !found || got != "无关值" {
					t.Errorf("已有重号的批次不应改写前面的键：%v %t %v", got, found, getErr)
				}
			}
			if !errors.Is(err, ErrCacheLockLost) {
				t.Errorf("重发已占用的票号应报告冲突：%v", err)
			}
			if got, found, err := manager.Get(key); err != nil || !found || got != "原值" {
				t.Errorf("重发票号覆盖了原值：%v %t %v", got, found, err)
			}
			if got := readBatchTestExpiry(t, backend, key); !got.Equal(expiry) {
				t.Errorf("重发票号改变了到期时间：%v，预期 %v", got, expiry)
			}
			if err := manager.Set(key, "新票", 0); err != nil {
				t.Fatalf("较新的票应能继续写入：%v", err)
			}
		})
	}
}

type interleavedTicketBatch struct {
	*batchRollbackFaultDriver
	beforeLast func()
	afterLast  func(error) error
}

func (driver *interleavedTicketBatch) UpdateWithExpiryContext(ctx context.Context, key string, ttl time.Duration, update func(interface{}, bool, time.Time) (interface{}, bool, *time.Time, error)) error {
	if key == "z-last" && driver.beforeLast != nil {
		before := driver.beforeLast
		driver.beforeLast = nil
		before()
	}
	err := driver.Driver.(ExpiryAtomicUpdater).UpdateWithExpiryContext(ctx, key, ttl, update)
	if key == "z-last" && driver.afterLast != nil {
		return driver.afterLast(err)
	}
	return err
}

func TestLateStoredTicketCannotAuthorizeBatchRollback(t *testing.T) {
	for name, factory := range batchRollbackBackends() {
		for _, stage := range []string{"commit", "rollback", "lost-proof"} {
			t.Run(name+"/"+stage, func(t *testing.T) {
				assertLateStoredTicket(t, factory(t), stage)
			})
		}
	}
}

func assertLateStoredTicket(t *testing.T, backend Driver, stage string) {
	t.Helper()
	other := NewCache(nil, backend)
	replace := func() {
		t.Helper()
		// 已写的键和序列同时失去，竞争批次可合法获得同一票并写入两个键。
		for _, key := range []string{"a-first", other.fenceSequenceKey()} {
			if err := backend.Delete(key); err != nil {
				t.Fatal(err)
			}
		}
		if err := other.SetMany(map[string]interface{}{"a-first": "竞争者", "z-last": "竞争者"}, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	fault := &batchRollbackFaultDriver{Driver: backend}
	interleaved := &interleavedTicketBatch{batchRollbackFaultDriver: fault, beforeLast: replace}
	var writer Driver = interleaved
	values := map[string]interface{}{"a-first": "批次值", "z-last": "批次值"}
	if stage == "lost-proof" {
		fault.failure = errors.New("驱动返回了传输错误")
		interleaved.afterLast = func(err error) error {
			if !errors.Is(err, ErrCacheLockLost) {
				t.Errorf("提交回调没有发现重号：%v", err)
			}
			// 在回调发现重号之后，证据键被淘汰且驱动只返回后发生的传输错误。
			if err := backend.Delete("z-last"); err != nil {
				t.Fatal(err)
			}
			return fault.failure
		}
	}
	if stage == "rollback" {
		writer = fault
		values["z-fail"] = "失败项"
		fault.failure = errors.New("中途发生后端错误")
		fault.beforeReply = func() {
			replace()
			// 竞争者对末键重新领提交票，信封仍保存与失败批次相同的来源票。
			if err := backend.Delete(other.fenceSequenceKey()); err != nil {
				t.Fatal(err)
			}
			if err := other.Update("z-last", time.Hour, func(value interface{}, _ bool) (interface{}, bool, error) {
				return value, false, nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	err := NewCache(nil, writer).SetMany(values, 0)
	if !errors.Is(err, ErrCacheLockLost) || fault.failure != nil && !errors.Is(err, fault.failure) {
		t.Errorf("失败批次应保留重号和原始错误：%v", err)
	}
	for _, key := range []string{"a-first", "z-last"} {
		wantFound := stage != "lost-proof" || key != "z-last"
		if got, found, err := other.Get(key); err != nil || found != wantFound || found && got != "竞争者" {
			t.Errorf("失败批次修改了竞争者的 %s：%v %t %v", key, got, found, err)
		}
	}
}
