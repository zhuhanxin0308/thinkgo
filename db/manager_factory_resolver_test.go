package db

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// 同步嵌套、传给另一协程的解析器及两个独立首访都必须诊断出真实的名称闭环。
func TestFactoryResolverDetectsCycles(t *testing.T) {
	for _, test := range []struct {
		name  string
		names []string
		roots []string
	}{
		{"self", []string{"a"}, []string{"a"}},
		{"nested", []string{"a", "b", "c"}, []string{"a"}},
		{"parallel", []string{"a", "b"}, []string{"a", "b"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := NewManager("a")
				begin := make(chan struct{})
				for i, name := range test.names {
					next := test.names[(i+1)%len(test.names)]
					if err := manager.RegisterFactoryWithResolver(name, func(resolve ConnectionResolver) (*DB, error) {
						<-begin
						result := make(chan error, 1)
						go func() {
							_, err := resolve(context.Background(), next)
							result <- err
						}()
						return nil, <-result
					}); err != nil {
						t.Fatal(err)
					}
				}
				results := make(chan error, len(test.roots))
				for _, root := range test.roots {
					go func() { _, err := manager.Connection(root); results <- err }()
				}
				synctest.Wait()
				close(begin)
				synctest.Wait()
				for range test.roots {
					select {
					case err := <-results:
						if !errors.Is(err, ErrConnectionDependencyCycle) {
							t.Fatalf("未返回可判别的循环：%v", err)
						}
						cycle := false
						for i := range test.names {
							names := append([]string{}, test.names[i:]...)
							names = append(names, test.names[:i+1]...)
							cycle = cycle || strings.Contains(err.Error(), strings.Join(names, " -> "))
						}
						if !cycle {
							t.Fatalf("错误未给出完整闭环：%v", err)
						}
					default:
						_ = manager.Close()
						t.Fatal("仍在等待已经形成的依赖环")
					}
				}
				if err := manager.Close(); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

// 共同依赖的第一次构建失败后允许重试；成功时多条依赖共享一个物理连接和一次关闭。
func TestFactoryResolverSharesAndRetriesDependencies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := NewManager("left")
		backend := &identityCountingConnection{id: NewConnectionID("shared")}
		transient := errors.New("暂时无法连接")
		begin := make(chan struct{})
		var calls atomic.Int32
		if err := manager.RegisterFactory("leaf", func() (*DB, error) {
			if calls.Add(1) == 1 {
				<-begin
				return nil, transient
			}
			return NewDB(backend), nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"left", "right"} {
			if err := manager.RegisterFactoryWithResolver(name, func(resolve ConnectionResolver) (*DB, error) {
				return resolve(context.Background(), "leaf")
			}); err != nil {
				t.Fatal(err)
			}
		}
		const callers = 20
		results := make(chan error, callers)
		for i := range callers {
			name := []string{"left", "right"}[i%2]
			go func() { _, err := manager.Connection(name); results <- err }()
		}
		synctest.Wait()
		close(begin)
		for range callers {
			if err := <-results; !errors.Is(err, transient) {
				t.Fatal(err)
			}
		}
		left, err := manager.Default()
		if err != nil {
			t.Fatal(err)
		}
		right, err := manager.Connection("right")
		if err != nil || left != right || calls.Load() != 2 {
			t.Fatalf("无环依赖未合并或无法重试：%p %p 次数=%d，错误=%v", left, right, calls.Load(), err)
		}
		if err := manager.Close(); err != nil || backend.closeCalls.Load() != 1 {
			t.Fatalf("共享连接未单次释放：%v，次数=%d", err, backend.closeCalls.Load())
		}
	})
}

// 同一构建可并发等待同一依赖。取消一条边后，仍在等待的另一条边必须继续阻止反向依赖。
func TestFactoryResolverCountsConcurrentWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := NewManager("a")
		back := make(chan struct{})
		canceled := make(chan error, 1)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := manager.RegisterFactoryWithResolver("b", func(resolve ConnectionResolver) (*DB, error) {
			<-back
			return resolve(context.Background(), "a")
		}); err != nil {
			t.Fatal(err)
		}
		if err := manager.RegisterFactoryWithResolver("a", func(resolve ConnectionResolver) (*DB, error) {
			go func() { _, err := resolve(ctx, "b"); canceled <- err }()
			return resolve(context.Background(), "b")
		}); err != nil {
			t.Fatal(err)
		}
		result := make(chan error, 1)
		go func() { _, err := manager.Default(); result <- err }()
		synctest.Wait()
		cancel()
		if err := <-canceled; !errors.Is(err, context.Canceled) {
			t.Fatalf("取消一个等待者失败：%v", err)
		}
		close(back)
		synctest.Wait()
		select {
		case err := <-result:
			if !errors.Is(err, ErrConnectionDependencyCycle) {
				t.Fatal(err)
			}
		default:
			_ = manager.Close()
			t.Fatal("取消一个等待者错误地删除了全部依赖")
		}
		if err := manager.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

// 工厂回调返回后解析权限立即结束。在途子构建只归管理器，自行完成并可被后续调用复用。
func TestFactoryResolverExpiresAndReleasesWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := NewManager("root")
		backend := &identityCountingConnection{id: NewConnectionID("leaf")}
		started, release := make(chan struct{}), make(chan struct{})
		if err := manager.RegisterFactory("leaf", func() (*DB, error) {
			close(started)
			<-release
			return NewDB(backend), nil
		}); err != nil {
			t.Fatal(err)
		}
		waiter := make(chan error, 1)
		var saved ConnectionResolver
		if err := manager.RegisterFactoryWithResolver("root", func(resolve ConnectionResolver) (*DB, error) {
			saved = resolve
			if _, err := resolve(nil, "leaf"); !errors.Is(err, ErrInvalidDatabaseContext) {
				t.Fatalf("无效上下文未被拒绝：%v", err)
			}
			go func() { _, err := resolve(context.Background(), "leaf"); waiter <- err }()
			<-started
			return NewDB(&fakeManagerConnection{}), nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := manager.Default(); err != nil {
			t.Fatal(err)
		}
		if _, err := saved(context.Background(), "root"); !errors.Is(err, ErrConnectionResolverExpired) {
			t.Fatalf("保存的旧解析器仍可访问连接：%v", err)
		}
		if err := <-waiter; !errors.Is(err, ErrConnectionResolverExpired) {
			t.Fatalf("回调已退出，在途等待仍然有效：%v", err)
		}
		close(release)
		if _, err := manager.Connection("leaf"); err != nil {
			t.Fatal(err)
		}
		if err := manager.Close(); err != nil || backend.closeCalls.Load() != 1 {
			t.Fatalf("管理器丢失了子构建的物理连接：%v", err)
		}
	})
}

func TestFactoryResolverGoexitAndClose(t *testing.T) {
	for _, closeFirst := range []bool{false, true} {
		t.Run(map[bool]string{false: "exit", true: "close"}[closeFirst], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := NewManager("parent")
				release := make(chan struct{})
				var saved ConnectionResolver
				if err := manager.RegisterFactoryWithResolver("child", func(resolve ConnectionResolver) (*DB, error) {
					saved = resolve
					<-release
					runtime.Goexit()
					return nil, nil
				}); err != nil {
					t.Fatal(err)
				}
				if err := manager.RegisterFactoryWithResolver("parent", func(resolve ConnectionResolver) (*DB, error) {
					return resolve(context.Background(), "child")
				}); err != nil {
					t.Fatal(err)
				}
				result, closed := make(chan error, 1), make(chan error, 1)
				go func() { _, err := manager.Default(); result <- err }()
				synctest.Wait()
				if closeFirst {
					go func() { closed <- manager.Close() }()
					synctest.Wait()
					if err := <-result; !errors.Is(err, ErrDatabaseManagerClosed) {
						t.Fatalf("关闭未唤醒父工厂：%v", err)
					}
					select {
					case <-closed:
						t.Fatal("子工厂仍运行，管理器已结束关闭")
					default:
					}
				}
				close(release)
				if !closeFirst {
					if err := <-result; !errors.Is(err, ErrConnectionFactoryAborted) {
						t.Fatalf("子工厂 Goexit 未结算：%v", err)
					}
					closed <- manager.Close()
				}
				if err := <-closed; err != nil {
					t.Fatal(err)
				}
				if _, err := saved(context.Background(), "child"); !errors.Is(err, ErrConnectionResolverExpired) {
					t.Fatalf("异常退出后解析器仍有效：%v", err)
				}
			})
		})
	}
}

// 即使唯一等待者已离开，管理器也要回收随后才连同错误返回的候选，并保留真实关闭错误。
func TestCanceledFactoryDependencyDiscardsFailedCandidate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager := NewManager("parent")
		closeErr := errors.New("驱动关闭失败")
		backend := &lifecycleConnection{closeErr: closeErr}
		factoryErr := errors.New("候选验证失败")
		started, release := make(chan struct{}), make(chan struct{})
		if err := manager.RegisterFactory("leaf", func() (*DB, error) {
			close(started)
			<-release
			return NewDB(backend), factoryErr
		}); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := manager.RegisterFactoryWithResolver("parent", func(resolve ConnectionResolver) (*DB, error) {
			return resolve(ctx, "leaf")
		}); err != nil {
			t.Fatal(err)
		}
		parent := make(chan error, 1)
		go func() { _, err := manager.Default(); parent <- err }()
		<-started
		cancel()
		if err := <-parent; !errors.Is(err, context.Canceled) {
			t.Fatalf("冷依赖的首次请求无法取消：%v", err)
		}
		close(release)
		synctest.Wait()
		if got := backend.closedTimes(); got != 1 {
			t.Errorf("无人继续等待时，失败候选关闭了 %d 次", got)
		}
		if err := manager.Close(); !errors.Is(err, closeErr) {
			t.Fatalf("关闭阶段丢失了候选清理错误：%v", err)
		}
	})
}

func TestFactoryErrorLeavesManagedDependencyUsable(t *testing.T) {
	manager := NewManager("broken")
	backend := &identityCountingConnection{id: NewConnectionID("managed")}
	dependency := NewDB(backend)
	if err := manager.Add("healthy", dependency); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("上层工厂失败")
	if err := manager.RegisterFactoryWithResolver("broken", func(resolve ConnectionResolver) (*DB, error) {
		existing, err := resolve(context.Background(), "healthy")
		return existing, errors.Join(err, failure)
	}); err != nil {
		t.Fatal(err)
	}
	got, err := manager.Default()
	if got != nil || !errors.Is(err, failure) {
		t.Fatalf("失败的工厂发布了连接：%p %v", got, err)
	}
	if err := dependency.WithConnection(func(Connection) error { return nil }); err != nil || backend.closeCalls.Load() != 0 {
		t.Fatalf("失败工厂提前关闭了托管依赖：%v", err)
	}
	if err := manager.Close(); err != nil || backend.closeCalls.Load() != 1 {
		t.Fatalf("托管连接未正确关闭：%v", err)
	}
}

type factoryAttachExitDriver struct {
	identityCountingConnection
	identityCalls atomic.Int32
	exit          func()
	closeExit     func()
}

func (d *factoryAttachExitDriver) ConnectionID() ConnectionID {
	if d.identityCalls.Add(1) == 2 {
		d.exit()
	}
	return d.id
}

func (d *factoryAttachExitDriver) Close() error {
	err := d.identityCountingConnection.Close()
	if d.closeExit != nil {
		d.closeExit()
	}
	return err
}

// 工厂已经交还候选后，挂载驱动或错误候选的关闭器仍可能异常退出。后台构建应结算并保留资源归属。
func TestFactoryDependencyWorkerDriverExit(t *testing.T) {
	panicCause := errors.New("驱动异常")
	rejection := errors.New("候选失败")
	closePanic := errors.New("挂载失败后关闭也异常")
	for _, mode := range []string{"attach-goexit", "attach-panic", "close-goexit", "close-panic", "both-goexit", "both-panic"} {
		t.Run(mode, func(t *testing.T) {
			manager := NewManager("parent")
			exit := func() {
				if strings.HasSuffix(mode, "goexit") {
					runtime.Goexit()
				}
				panic(panicCause)
			}
			attach := &factoryAttachExitDriver{exit: exit}
			attach.id = NewConnectionID("candidate")
			if strings.HasPrefix(mode, "both") {
				attach.exit = func() { panic(panicCause) }
				attach.closeExit = func() {
					if strings.HasSuffix(mode, "goexit") {
						runtime.Goexit()
					}
					panic(closePanic)
				}
			}
			var closeCalls atomic.Int32
			closeDriver := &managerCloseCallback{close: func() error {
				closeCalls.Add(1)
				exit()
				return nil
			}}
			if err := manager.RegisterFactory("child", func() (*DB, error) {
				if !strings.HasPrefix(mode, "close") {
					return NewDB(attach), nil
				}
				return NewDB(closeDriver), rejection
			}); err != nil {
				t.Fatal(err)
			}
			if err := manager.RegisterFactoryWithResolver("parent", func(resolve ConnectionResolver) (*DB, error) {
				return resolve(context.Background(), "child")
			}); err != nil {
				t.Fatal(err)
			}
			db, err := manager.Default()
			if db != nil || !errors.Is(err, ErrConnectionFactoryAborted) || strings.HasSuffix(mode, "panic") && !errors.Is(err, panicCause) {
				t.Fatalf("后台驱动退出未交付到等待者：%p %v", db, err)
			}
			closed := manager.Close()
			if strings.HasPrefix(mode, "both") {
				if !errors.Is(err, panicCause) || !errors.Is(err, ErrConnectionCloseAborted) ||
					strings.HasSuffix(mode, "panic") && !errors.Is(err, closePanic) ||
					!errors.Is(closed, ErrConnectionCloseAborted) || attach.closeCalls.Load() != 1 {
					t.Fatalf("候选关闭覆盖了已知的挂载错误：%v，关闭=%v，次数=%d", err, closed, attach.closeCalls.Load())
				}
			} else if strings.HasPrefix(mode, "attach") {
				if closed != nil || attach.closeCalls.Load() != 1 {
					t.Fatalf("挂载中止的候选未完整回收：%v，次数=%d", closed, attach.closeCalls.Load())
				}
			} else if !errors.Is(closed, ErrConnectionCloseAborted) || closeCalls.Load() != 1 {
				t.Fatalf("失败关闭没有保留不确定结果：%v，次数=%d", closed, closeCalls.Load())
			} else if !errors.Is(err, rejection) || !errors.Is(err, ErrConnectionCloseAborted) {
				t.Fatalf("等待者没有收到原工厂和清理的两项错误：%v", err)
			}
		})
	}
}
