package cache

import (
	"context"
	"errors"
	"testing"
	"time"
)

// 在预检结束后才引入竞争写，验证回滚的逐键原子回调也能阻止后续补偿。
type lateRollbackTicketDriver struct {
	*batchRollbackFaultDriver
	beforeRollback func()
	replyError     error
}

func (driver *lateRollbackTicketDriver) UpdateWithExpiryContext(ctx context.Context, key string, ttl time.Duration, update func(interface{}, bool, time.Time) (interface{}, bool, *time.Time, error)) error {
	if driver.injected && key == "b-second" && driver.beforeRollback != nil {
		driver.beforeRollback()
		driver.beforeRollback = nil
		result := driver.batchRollbackFaultDriver.UpdateWithExpiryContext(ctx, key, ttl, update)
		if driver.replyError != nil {
			return driver.replyError
		}
		return result
	}
	return driver.batchRollbackFaultDriver.UpdateWithExpiryContext(ctx, key, ttl, update)
}

func TestBatchRollbackRejectsConflictingCommittedOrigin(t *testing.T) {
	for name, factory := range batchRollbackBackends() {
		for _, stage := range []string{"预检", "回滚", "回滚应答丢失"} {
			t.Run(name+"/"+stage, func(t *testing.T) {
				assertBatchRollbackRejectsConflictingOrigin(t, factory(t), stage)
			})
		}
	}
}

func assertBatchRollbackRejectsConflictingOrigin(t *testing.T, raw Driver, stage string) {
	t.Helper()
	other := NewCache(nil, raw)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(other.Set("pad-initial", "先领第一票", 0))
	proofKey, protectedKey := "b-second", "a-first"
	if stage == "预检" {
		// 反序补偿先访问无从区分的次键，因此必须在任何补偿之前检查首键。
		proofKey, protectedKey = protectedKey, proofKey
	}
	var protectedExpiry time.Time
	replace := func() {
		for _, key := range []string{proofKey, protectedKey, other.fenceSequenceKey()} {
			must(raw.Delete(key))
		}
		must(other.Set("pad-reissue", "先领第一票", 0))
		must(other.Set(protectedKey, "应保留的竞争值", time.Hour))
		protectedExpiry = readBatchTestExpiry(t, raw, protectedKey)
		must(raw.Delete(other.fenceSequenceKey()))
		must(other.Set(proofKey, "来自另一来源的竞争值", time.Hour))
		must(raw.Delete(other.fenceSequenceKey()))
		must(other.Update(proofKey, time.Hour, func(value interface{}, _ bool) (interface{}, bool, error) {
			return value, false, nil
		}))
	}
	writeErr := errors.New("末键写入失败")
	driver := &lateRollbackTicketDriver{batchRollbackFaultDriver: &batchRollbackFaultDriver{Driver: raw, failure: writeErr}}
	if stage == "预检" {
		driver.beforeReply = replace
	} else {
		driver.beforeRollback = replace
		if stage == "回滚应答丢失" {
			driver.replyError = errors.New("回滚应答丢失")
		}
	}
	err := NewCache(nil, driver).SetMany(map[string]interface{}{
		"a-first": "批次首键", "b-second": "批次次键", "z-fail": "失败项",
	}, 0)
	if !errors.Is(err, writeErr) || !errors.Is(err, ErrCacheLockLost) || driver.replyError != nil && !errors.Is(err, driver.replyError) {
		t.Errorf("应保留写入错误、所有权丢失和实际的回滚应答错误：%v", err)
	}
	for key, want := range map[string]string{proofKey: "来自另一来源的竞争值", protectedKey: "应保留的竞争值"} {
		if got, found, err := other.Get(key); err != nil || !found || got != want {
			t.Errorf("失败批次不能撤销竞争者的值：%s=%v，存在 %t，错误 %v", key, got, found, err)
		}
	}
	if expiry := readBatchTestExpiry(t, raw, protectedKey); !expiry.Equal(protectedExpiry) {
		t.Errorf("失败批次不能修改竞争者的绝对有效期：实际 %v，期望 %v", expiry, protectedExpiry)
	}
}
