//go:build cgo

package db

import "testing"

// 一次突发装配中所有回调先同时在途，再顺序返回；之后没有任何新交接或 Close 帮助回收。
func TestManagerSQLiteIdleAfterConcurrentLeasePeak(t *testing.T) {
	primary, driver := newSQLiteQuoteDatabase(t)
	manager := NewManager("primary")
	if err := manager.Add("primary", primary); err != nil {
		t.Fatal(err)
	}
	owner, err := primary.managedConnectionHandle()
	if err != nil {
		t.Fatal(err)
	}
	const peak = 4096
	var enter func(int) error
	enter = func(outstanding int) error {
		alias := NewDB(driver)
		return alias.WithConnection(func(connection Connection) error {
			if err := manager.DiscardUnregistered(alias); err != nil {
				return err
			}
			if outstanding > 1 {
				return enter(outstanding - 1)
			}
			if active := pendingInheritedLeaseCount(owner); active != peak {
				t.Errorf("峰值时应持有全部租约: 实际 %d", active)
			}
			_, err := connection.(ContextualRawQueryable).QueryContext(t.Context(), "SELECT 1")
			return err
		})
	}
	if err := enter(peak); err != nil {
		t.Fatal(err)
	}
	if retained := pendingInheritedLeaseCount(owner); retained != 0 {
		t.Errorf("业务已完全空闲，无后续交接时仍持有 %d 个已结束租约", retained)
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
}
