package db

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

// 包装器关闭可因调用方上下文中止，此时关闭底层驱动的职责仍须交给其物理所有者。
func TestDiscardAfterCanceledAliasClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		driver := &identityCountingConnection{id: NewConnectionID("审查")}
		manager := NewManager("primary")
		if err := manager.Add("primary", NewDB(driver)); err != nil {
			t.Fatal(err)
		}
		alias := NewDB(driver)
		release := make(chan struct{})
		go func() {
			if err := alias.WithConnection(func(Connection) error { <-release; return nil }); err != nil {
				t.Error(err)
			}
		}()
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := alias.CloseContext(ctx); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if err := manager.DiscardUnregistered(alias); err != nil {
			t.Fatal(err)
		}
		managerResult := make(chan error, 1)
		go func() { managerResult <- manager.Close() }()
		synctest.Wait()
		if got := driver.closeCalls.Load(); got != 0 {
			t.Errorf("候选尚有租约，管理器已提前关闭 %d 次", got)
		}
		close(release)
		if err := <-managerResult; err != nil {
			t.Fatal(err)
		}
		if err := alias.Close(); err != nil {
			t.Fatal(err)
		}
		if got := driver.closeCalls.Load(); got != 1 {
			t.Fatalf("同一物理驱动被关闭 %d 次", got)
		}
	})
}

// 旧包装器的 Close 已在等待租约时，移交后不能再从等待点获得物理关闭权。
func TestDiscardRevokesWaitingWrapperClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := NewManager("primary")
		driver := &identityCountingConnection{id: NewConnectionID("关闭权转移")}
		if err := manager.Add("primary", NewDB(driver)); err != nil {
			t.Fatal(err)
		}
		alias := NewDB(driver)
		release := make(chan struct{})
		go func() { _ = alias.WithConnection(func(Connection) error { <-release; return nil }) }()
		synctest.Wait()
		pending := make(chan error, 1)
		go func() { pending <- alias.Close() }()
		synctest.Wait()
		if err := manager.DiscardUnregistered(alias); err != nil {
			t.Fatal(err)
		}
		close(release)
		if err := <-pending; err != nil || driver.closeCalls.Load() != 0 {
			t.Errorf("移交前等待的 Close 恢复后重获了物理关闭权，错误 %v，次数 %d", err, driver.closeCalls.Load())
		}
		if err := manager.Close(); err != nil || driver.closeCalls.Load() != 1 {
			t.Fatalf("仅应由管理器关闭一次，错误 %v，次数 %d", err, driver.closeCalls.Load())
		}
	})
}

// 无法撤销在管理器获知别名前已经开始的物理关闭，应复用其终态并封闭已失效的主连接。
func TestDiscardRecognizesAlreadyClosedPhysicalAlias(t *testing.T) {
	manager := NewManager("primary")
	driver := &identityCountingConnection{id: NewConnectionID("先关闭")}
	primary, alias := NewDB(driver), NewDB(driver)
	if err := manager.Add("primary", primary); err != nil {
		t.Fatal(err)
	}
	if err := alias.Close(); err != nil {
		t.Fatal(err)
	}
	if err := manager.DiscardUnregistered(alias); !errors.Is(err, ErrDatabaseClosed) {
		t.Errorf("应报告别名已提前物理关闭: %v", err)
	}
	if err := primary.WithConnection(func(Connection) error { return nil }); !errors.Is(err, ErrDatabaseClosed) {
		t.Errorf("不应再借出已被关闭的物理连接: %v", err)
	}
	if err := manager.Add("late", NewDB(driver)); !errors.Is(err, ErrDatabaseClosed) {
		t.Errorf("不应再向已物理关闭的句柄注册新包装器: %v", err)
	}
	if err := manager.Close(); err != nil || driver.closeCalls.Load() != 1 {
		t.Fatalf("重复关闭了别名已释放的物理驱动，次数 %d，错误 %v", driver.closeCalls.Load(), err)
	}
}
