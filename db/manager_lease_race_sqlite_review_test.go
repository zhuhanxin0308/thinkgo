//go:build cgo

package db

import (
	"sync"
	"testing"
)

// 已准入的回调和候选的交还同时继续，无论谁先取得锁，最后都不应产生失去通知的观察者。
func TestSQLiteLeaseReturnRacesWithOwnerRegistration(t *testing.T) {
	primary, physical := newSQLiteQuoteDatabase(t)
	manager := NewManager("primary")
	if err := manager.Add("primary", primary); err != nil {
		t.Fatal(err)
	}
	owner, err := primary.managedConnectionHandle()
	if err != nil {
		t.Fatal(err)
	}
	const rounds, parallel = 12, 64
	for range rounds {
		start := make(chan struct{})
		var ready, done sync.WaitGroup
		ready.Add(parallel)
		for range parallel {
			alias := NewDB(physical)
			done.Go(func() {
				if err := alias.WithConnection(func(Connection) error {
					ready.Done()
					<-start
					return nil
				}); err != nil {
					t.Errorf("持有租约失败: %v", err)
				}
			})
			done.Go(func() {
				<-start
				if err := manager.DiscardUnregistered(alias); err != nil {
					t.Errorf("同时交还失败: %v", err)
				}
			})
		}
		ready.Wait()
		close(start)
		done.Wait()
		if left := pendingInheritedLeaseCount(owner); left != 0 {
			t.Fatalf("并发归还和登记留下了 %d 个已经结束的租约", left)
		}
	}
	if _, err := primary.Query("SELECT 1"); err != nil {
		t.Fatal(err)
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
}
