//go:build cgo

package db

import (
	"context"
	"database/sql"
	"sync/atomic"
	"testing"
	"testing/synctest"

	_ "github.com/mattn/go-sqlite3"
	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
)

type leaseHistorySQLite struct {
	*SQLConnection
	closes atomic.Int32
}

func (driver *leaseHistorySQLite) Close() error {
	driver.closes.Add(1)
	return driver.SQLConnection.Close()
}

type leaseCloseWaitProbe struct {
	context.Context
	waits int
}

func (probe *leaseCloseWaitProbe) Done() <-chan struct{} {
	probe.waits++
	return probe.Context.Done()
}

// 同时保留两端的真实 SQLite 租约，在已开始的关闭操作中交回几千个短暂包装器。
// 先归还最早的租约后，迟到的回调仍须能使用同一数据库。
func TestManagerSQLiteHistoryDoesNotOutliveDiscardedAliases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		raw, err := sql.Open("sqlite3", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer raw.Close()
		physical := &leaseHistorySQLite{SQLConnection: NewSQLConnection(raw, &builder.Sqlite{})}
		primary := NewDB(physical)
		manager := NewManager("primary")
		if err := manager.Add("primary", primary); err != nil {
			t.Fatal(err)
		}
		owner, err := primary.managedConnectionHandle()
		if err != nil {
			t.Fatal(err)
		}
		hold := func() chan struct{} {
			alias, release := NewDB(physical), make(chan struct{})
			go func() {
				err := alias.WithConnection(func(connection Connection) error {
					<-release
					rows, err := connection.(ContextualRawQueryable).QueryContext(t.Context(), "SELECT 42 AS answer")
					if err == nil && (len(rows) != 1 || rows[0]["answer"] != int64(42)) {
						t.Errorf("在途查询返回错误的行: %v", rows)
					}
					return err
				})
				if err != nil {
					t.Errorf("归还前实际数据库已经失效: %v", err)
				}
			}()
			synctest.Wait()
			if err := manager.DiscardUnregistered(alias); err != nil {
				t.Fatal(err)
			}
			return release
		}
		first := hold()
		result := make(chan error, 1)
		go func() { result <- manager.Close() }()
		synctest.Wait()

		const shortAliases = 4096
		for range shortAliases {
			alias := NewDB(physical)
			if err := alias.WithConnection(func(Connection) error {
				return manager.DiscardUnregistered(alias)
			}); err != nil {
				t.Fatal(err)
			}
		}
		last := hold()
		if references := pendingInheritedLeaseCount(owner); references != 2 {
			t.Errorf("只有两个在途回调，仍保留了 %d 个通道引用", references)
		}
		close(first)
		synctest.Wait()
		if got := physical.closes.Load(); got != 0 {
			t.Errorf("迟到回调尚未归还，物理数据库已被关闭 %d 次", got)
		}
		close(last)
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		// 同一物理句柄的后续关闭可以直接取得终态，不应再逐个等待历史通道。
		probe := &leaseCloseWaitProbe{Context: t.Context()}
		if err := owner.closeContext(probe, false); err != nil || probe.waits > 1 {
			t.Errorf("重复关闭触发了 %d 次等待，错误 %v", probe.waits, err)
		}
		if got := physical.closes.Load(); got != 1 {
			t.Errorf("物理数据库应只关闭一次，实际 %d 次", got)
		}
		owner.leaseMu.Lock()
		defer owner.leaseMu.Unlock()
		if owner.priorLeases != nil {
			t.Errorf("物理关闭后仍持有 %d 个租约记录", owner.priorLeases.Len())
		}
	})
}
