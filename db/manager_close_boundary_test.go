package db

import (
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

type managerCloseCallback struct {
	fakeManagerConnection
	close func() error
}

func (connection *managerCloseCallback) Close() error { return connection.close() }

// 第一个真正关停的驱动异常退出，后继驱动及工厂仍须排空，所有后续调用共享失败结果。
func TestManagerCloseSettlesExceptionalDriver(t *testing.T) {
	for _, mode := range []string{"panic", "Goexit"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := NewManager("primary")
				failure := errors.New("后续驱动关闭失败")
				var calls atomic.Int32
				for _, name := range []string{"first", "second"} {
					driver := &managerCloseCallback{close: func() error {
						if calls.Add(1) == 1 {
							if mode == "panic" {
								panic("关闭异常")
							}
							runtime.Goexit()
						}
						return failure
					}}
					if err := manager.Add(name, NewDB(driver)); err != nil {
						t.Fatal(err)
					}
				}
				release := make(chan struct{})
				if err := manager.RegisterFactory("primary", func() (*DB, error) {
					<-release
					return nil, failure
				}); err != nil {
					t.Fatal(err)
				}
				go func() { _, _ = manager.Default() }()
				synctest.Wait()
				exited := make(chan any, 1)
				go func() {
					defer func() { exited <- recover() }()
					_ = manager.Close()
					t.Error("异常驱动导致的原始协程退出被吞掉")
				}()
				synctest.Wait()
				select {
				case value := <-exited:
					t.Error("工厂仍在运行时关闭已经退出")
					exited <- value
				default:
				}
				waiter := make(chan error, 1)
				go func() { waiter <- manager.Close() }()
				close(release)
				if value := <-exited; mode == "panic" && value != "关闭异常" || mode == "Goexit" && value != nil {
					t.Fatalf("驱动退出原因被替换: %v", value)
				}
				if err := <-waiter; !errors.Is(err, ErrConnectionCloseAborted) || !errors.Is(err, failure) {
					t.Errorf("并发关闭遗漏驱动失败: %v", err)
				}
				if calls.Load() != 2 || !errors.Is(manager.Close(), failure) || !errors.Is(manager.Close(), ErrConnectionCloseAborted) {
					t.Fatalf("应关闭全部驱动并保留错误，次数 %d，错误 %v", calls.Load(), manager.Close())
				}
			})
		})
	}
}

// 同一物理连接的候选包装器在 Add 之前借出的操作，必须能正常完成后再关闭驱动。
func TestManagerCloseDrainsLeaseAcquiredBeforeAttach(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		driver := &identityCountingConnection{id: NewConnectionID("shared")}
		manager := NewManager("first")
		if err := manager.Add("first", NewDB(driver)); err != nil {
			t.Fatal(err)
		}
		second := NewDB(driver)
		release := make(chan struct{})
		go func() {
			if err := second.WithConnection(func(Connection) error { <-release; return nil }); err != nil {
				t.Error(err)
			}
		}()
		synctest.Wait()
		if err := manager.Add("second", second); err != nil {
			t.Fatal(err)
		}
		closed := make(chan error, 1)
		go func() { closed <- manager.Close() }()
		synctest.Wait()
		if driver.closeCalls.Load() != 0 {
			t.Error("挂载前已取得的租约仍在使用，驱动被提前关闭")
		}
		close(release)
		if err := <-closed; err != nil || driver.closeCalls.Load() != 1 {
			t.Fatalf("租约退出后应只关闭一次，错误 %v，次数 %d", err, driver.closeCalls.Load())
		}
	})
}

// 候选清理期间，同一物理连接不能被注册成可用服务；已开始的清理须归入管理器的关闭结果。
func TestManagerDrainsUnpublishedConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := NewManager("primary")
		release := make(chan struct{})
		failure := errors.New("未发布连接关闭失败")
		var calls atomic.Int32
		driver := &managerCloseCallback{close: func() error {
			calls.Add(1)
			<-release
			return failure
		}}
		discarded := make(chan error, 1)
		go func() { discarded <- manager.DiscardUnregistered(NewDB(driver), NewDB(driver)) }()
		synctest.Wait()
		if err := manager.Add("primary", NewDB(driver)); !errors.Is(err, ErrDatabaseClosed) {
			t.Errorf("正在清理的物理连接必须拒绝挂载：%v", err)
		}
		closed := make(chan error, 1)
		go func() { closed <- manager.Close() }()
		synctest.Wait()
		select {
		case err := <-closed:
			t.Errorf("尚未完成候选清理，管理器提前返回 %v", err)
			closed <- err
		default:
		}
		close(release)
		if !errors.Is(<-discarded, failure) || !errors.Is(<-closed, failure) || calls.Load() != 1 {
			t.Fatal("候选清理错误或按物理连接去重的关闭次数丢失")
		}
	})
}

// 放弃者即使仍被调用方持有，也不能再使用自己原来的关闭权。
func TestDiscardedWrappersSharePhysicalCloseOwner(t *testing.T) {
	for _, published := range []bool{false, true} {
		manager := NewManager("primary")
		driver := &identityCountingConnection{id: NewConnectionID("候选")}
		if published {
			if err := manager.Add("primary", NewDB(driver)); err != nil {
				t.Fatal(err)
			}
		}
		first, second := NewDB(driver), NewDB(driver)
		if err := manager.DiscardUnregistered(first, second); err != nil {
			t.Fatal(err)
		}
		for _, wrapper := range []*DB{second, first, second} {
			if err := wrapper.WithConnection(func(Connection) error { return nil }); !errors.Is(err, ErrDatabaseClosed) {
				t.Fatalf("放弃的包装器仍能借出连接: %v", err)
			}
			if err := wrapper.Close(); err != nil {
				t.Fatal(err)
			}
		}
		expected := int64(1)
		if published {
			expected = 0
		}
		if calls := driver.closeCalls.Load(); calls != expected {
			t.Errorf("存在已发布连接 %t 时应关闭 %d 次，实际 %d", published, expected, calls)
		}
		if err := manager.Close(); err != nil || driver.closeCalls.Load() != 1 {
			t.Fatalf("管理器结束后应恰好物理关闭一次，已发布 %t，次数 %d，错误 %v", published, driver.closeCalls.Load(), err)
		}
	}
}

// 物理关闭已经等待早期租约时，新登记的弃用别名仍须加入同一次排空。
func TestDiscardDuringDrainIncludesNewAliasLease(t *testing.T) {
	for _, published := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			manager := NewManager("primary")
			driver := &identityCountingConnection{id: NewConnectionID("排空中")}
			first, second := NewDB(driver), NewDB(driver)
			if published {
				if err := manager.Add("primary", first); err != nil {
					t.Fatal(err)
				}
			}
			firstDone, secondDone := make(chan struct{}), make(chan struct{})
			for wrapper, release := range map[*DB]chan struct{}{first: firstDone, second: secondDone} {
				go func() {
					if err := wrapper.WithConnection(func(Connection) error { <-release; return nil }); err != nil {
						t.Error(err)
					}
				}()
			}
			synctest.Wait()
			result := make(chan error, 2)
			go func() {
				if published {
					result <- manager.Close()
				} else {
					result <- manager.DiscardUnregistered(first)
				}
			}()
			synctest.Wait()
			go func() { result <- manager.DiscardUnregistered(second) }()
			synctest.Wait()
			close(firstDone)
			synctest.Wait()
			if calls := driver.closeCalls.Load(); calls != 0 {
				t.Errorf("已发布 %t 时迟到租约未释放，已物理关闭 %d 次", published, calls)
			}
			close(secondDone)
			for range 2 {
				if err := <-result; err != nil {
					t.Fatal(err)
				}
			}
			if calls := driver.closeCalls.Load(); calls != 1 {
				t.Errorf("所有租约归还后应关闭一次，实际 %d", calls)
			}
		})
	}
}

// 获准构建的工厂可能返回已托管连接的独立包装器；物理关停前要等它交还所有权。
func TestManagerCloseDrainsAdmittedFactoryAlias(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := NewManager("primary")
		driver := &identityCountingConnection{id: NewConnectionID("工厂别名")}
		if err := manager.Add("primary", NewDB(driver)); err != nil {
			t.Fatal(err)
		}
		alias := NewDB(driver)
		releaseLease, releaseFactory := make(chan struct{}), make(chan struct{})
		if err := manager.RegisterFactory("alias", func() (*DB, error) {
			go func() {
				if err := alias.WithConnection(func(Connection) error { <-releaseLease; return nil }); err != nil {
					t.Error(err)
				}
			}()
			<-releaseFactory
			return alias, nil
		}); err != nil {
			t.Fatal(err)
		}
		built := make(chan error, 1)
		go func() { _, err := manager.Connection("alias"); built <- err }()
		synctest.Wait()
		closed := make(chan error, 1)
		go func() { closed <- manager.Close() }()
		synctest.Wait()
		if driver.closeCalls.Load() != 0 {
			t.Error("工厂尚未交还候选，物理连接已被关闭")
		}
		close(releaseFactory)
		if err := <-built; !errors.Is(err, ErrDatabaseManagerClosed) {
			t.Fatalf("关闭期间不得发布候选: %v", err)
		}
		synctest.Wait()
		if driver.closeCalls.Load() != 0 {
			t.Error("工厂交回的别名仍有租约，物理连接已被关闭")
		}
		close(releaseLease)
		if err := <-closed; err != nil || driver.closeCalls.Load() != 1 {
			t.Fatalf("管理器应在工厂租约结束后关闭一次，错误 %v，次数 %d", err, driver.closeCalls.Load())
		}
	})
}
