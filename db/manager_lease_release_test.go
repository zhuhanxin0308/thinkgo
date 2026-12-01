package db

import (
	"errors"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
)

func pendingInheritedLeaseCount(owner *managedConnection) int {
	owner.leaseMu.Lock()
	defer owner.leaseMu.Unlock()
	if owner.priorLeases == nil {
		return 0
	}
	return owner.priorLeases.Len()
}

// 最后一笔操作归还后，仍在线的管理器、来源句柄和移交组都应解除本轮观察关系。
func TestDiscardedLeaseReleasesSourceAndObserverReferences(t *testing.T) {
	driver := &identityCountingConnection{id: NewConnectionID("归还租约")}
	manager := NewManager("primary")
	defer manager.Close()
	primary := NewDB(driver)
	if err := manager.Add("primary", primary); err != nil {
		t.Fatal(err)
	}
	alias := NewDB(driver)
	source, owner := alias.connection, primary.connection
	var group *inheritedLeaseGroup
	err := alias.WithConnection(func(Connection) error {
		if source.sharedLeases != nil || owner.priorLeases != nil {
			t.Fatal("普通借用已经建立了移交关系")
		}
		if err := manager.DiscardUnregistered(alias); err != nil {
			return err
		}
		group = source.sharedLeases
		if group == nil || group.owners[owner] == nil {
			t.Fatal("管理器没有承接仍在执行的租约")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if source.sharedLeases != nil || source.leasesDone != nil || group.owners != nil || owner.priorLeases != nil {
		t.Fatal("操作归还后，来源、移交组或管理器仍持有本轮租约的引用")
	}
}

// 一批同时借出的候选在归还后不再有新的交接，长期租约也不应让它们留在管理器里。
func TestDiscardedLeaseBurstReleasesOwnersWithoutAnotherHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		driver := &identityCountingConnection{id: NewConnectionID("成批借用")}
		manager := NewManager("primary")
		primary := NewDB(driver)
		if err := manager.Add("primary", primary); err != nil {
			t.Fatal(err)
		}
		owner, err := primary.managedConnectionHandle()
		if err != nil {
			t.Fatal(err)
		}
		const burst = 1024
		failure := errors.New("操作已结束")
		long, short := make(chan struct{}), make(chan struct{})
		var shortDone sync.WaitGroup
		for index := range burst + 1 {
			alias := NewDB(driver)
			release := long
			if index != 0 {
				release = short
				shortDone.Add(1)
			}
			go func() {
				if index != 0 {
					defer shortDone.Done()
				}
				err := alias.WithConnection(func(Connection) error {
					if err := manager.DiscardUnregistered(alias); err != nil {
						return err
					}
					<-release
					if index == 1 {
						runtime.Goexit()
					}
					return failure
				})
				if !errors.Is(err, failure) {
					t.Errorf("归还候选时丢失原操作结果: %v", err)
				}
			}()
		}
		synctest.Wait()
		if got := pendingInheritedLeaseCount(owner); got != burst+1 {
			t.Errorf("管理器应持有全部仍在使用的租约，实际 %d", got)
		}
		close(short)
		shortDone.Wait()
		if got := pendingInheritedLeaseCount(owner); got != 1 {
			t.Errorf("只剩一个长期租约，当前仍持有 %d 个租约", got)
		}
		closed := make(chan error, 1)
		go func() { closed <- manager.Close() }()
		synctest.Wait()
		if calls := driver.closeCalls.Load(); calls != 0 {
			t.Errorf("长期租约归还前驱动已关闭 %d 次", calls)
		}
		close(long)
		if err := <-closed; err != nil || driver.closeCalls.Load() != 1 {
			t.Errorf("驱动关闭次数 %d，错误 %v", driver.closeCalls.Load(), err)
		}
		if got := pendingInheritedLeaseCount(owner); got != 0 {
			t.Errorf("全部操作结束后仍持有 %d 个租约", got)
		}
	})
}

// 物理关闭已开始时，迟到的弃用只需拒绝仍在使用的来源，不能把尚待摘除的节点视为在途操作。
func TestDiscardAfterPhysicalCloseChecksInheritedLeaseCompletion(t *testing.T) {
	closing, finishClose := make(chan struct{}), make(chan struct{})
	driver := &managerCloseCallback{close: func() error {
		close(closing)
		<-finishClose
		return nil
	}}
	manager := NewManager("primary")
	primary := NewDB(driver)
	if err := manager.Add("primary", primary); err != nil {
		t.Fatal(err)
	}
	source, active, finished := NewDB(driver), NewDB(driver), NewDB(driver)
	entered, finishLease, released := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		released <- source.WithConnection(func(Connection) error {
			close(entered)
			<-finishLease
			return nil
		})
	}()
	<-entered
	middle := finished.connection
	if !middle.inheritLeases(source.connection, true) || !active.connection.inheritLeases(source.connection, true) {
		t.Fatal("物理关闭前应能交接在途租约")
	}
	closed := make(chan error, 1)
	go func() { closed <- manager.Close() }()
	<-closing
	if err := manager.DiscardUnregistered(active); !errors.Is(err, ErrDatabaseClosed) {
		t.Errorf("物理关闭开始后应拒绝仍在使用的候选：%v", err)
	}
	group := source.connection.sharedLeases
	group.mu.Lock()
	close(finishLease)
	<-group.done
	// 来源操作已经完成，故意让同步摘除稍候执行，以确认关闭方使用实际的租约状态。
	err := manager.DiscardUnregistered(finished)
	reopened := primary.connection.inheritLeases(middle, true)
	group.mu.Unlock()
	close(finishClose)
	if err != nil || reopened {
		t.Errorf("已归还的候选应能弃用且不能重新挂载，弃用错误 %v，重新挂载 %t", err, reopened)
	}
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
}
