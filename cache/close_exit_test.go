package cache

import (
	"errors"
	"runtime"
	"testing"
	"testing/synctest"

	"github.com/zhuhanxin0308/thinkgo/v3/cache/driver"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/cleanup"
)

type exitCloseDriver struct {
	*driver.Memory
	close func() error
	calls int
}

func (d *exitCloseDriver) Close() error {
	d.calls++
	return d.close()
}

func TestCacheCloseCompletesUniqueDriversAfterExit(t *testing.T) {
	for _, first := range []string{"panic", "goexit"} {
		t.Run(first, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				entered, proceed := make(chan struct{}), make(chan struct{})
				firstPanic := errors.New("首个驱动异常")
				otherError := errors.New("第二个驱动关闭失败")
				lastError := errors.New("末个驱动关闭失败")
				calls := 0
				closeNext := func() error {
					calls++
					// 按回调实际执行顺序安排故障，避免依赖 store 映射顺序。
					switch calls {
					case 1:
						close(entered)
						<-proceed
						if first == "panic" {
							panic(firstPanic)
						}
						runtime.Goexit()
					case 2:
						return otherError
					}
					return lastError
				}
				manager := NewCache(nil, nil)
				var drivers []*exitCloseDriver
				for _, name := range []string{"orders", "users", "stock"} {
					d := &exitCloseDriver{Memory: driver.NewMemory(), close: closeNext}
					drivers = append(drivers, d)
					if err := manager.RegisterStore(name, d); err != nil {
						t.Fatal(err)
					}
				}
				if err := manager.RegisterStore("alias", drivers[0]); err != nil {
					t.Fatal(err)
				}
				var recovered any
				var resumed bool
				go func() {
					func() {
						defer func() { recovered = recover() }()
						_ = manager.Close()
					}()
					resumed = true
				}()
				<-entered
				if err := manager.RegisterStore("late", drivers[0]); !errors.Is(err, ErrCacheClosed) {
					t.Fatalf("关闭期间仍允许注册: %v", err)
				}
				var waited error
				waiting := make(chan struct{})
				go func() {
					close(waiting)
					waited = manager.Close()
				}()
				<-waiting
				close(proceed)
				synctest.Wait()
				if first == "panic" && (recovered != firstPanic || !resumed) ||
					first == "goexit" && (recovered != nil || resumed) {
					t.Errorf("首个关闭者的异常改变: recovered=%v resumed=%v", recovered, resumed)
				}
				for _, d := range drivers {
					if d.calls != 1 {
						t.Errorf("唯一驱动关闭了 %d 次", d.calls)
					}
				}
				if repeated := manager.Close(); !errors.Is(waited, lastError) || waited != repeated {
					t.Errorf("等待及重复关闭没有取得同一完整结果: %v, %v", waited, repeated)
				}
				failures, ok := waited.(interface{ Unwrap() []error })
				if !ok || len(failures.Unwrap()) != len(drivers) || !errors.Is(waited, otherError) ||
					first == "goexit" && !errors.Is(waited, cleanup.ErrAborted) {
					t.Errorf("关闭结果没有记录每个独立驱动的故障: %v", waited)
				}
			})
		})
	}
}

func TestCacheCloseMultipleExitsFollowNativeDefer(t *testing.T) {
	panicValue := errors.New("驱动异常")
	raise := func() error { panic(panicValue) }
	exit := func() error { runtime.Goexit(); return nil }
	for name, callbacks := range map[string][2]func() error{
		"panic 后 Goexit": {raise, exit},
		"Goexit 后 panic": {exit, raise},
	} {
		t.Run(name, func(t *testing.T) {
			// 使用同协程的原生 defer 作对照，分别观察 recover 所见值和协程是否继续。
			observe := func(run func()) (value any, resumed bool) {
				done := make(chan struct{})
				go func() {
					defer close(done)
					func() {
						defer func() { value = recover() }()
						run()
					}()
					resumed = true
				}()
				<-done
				return
			}
			want, wantResumed := observe(func() {
				defer callbacks[1]()
				defer callbacks[0]()
			})
			calls := 0
			next := func() error {
				callback := callbacks[calls]
				calls++
				return callback()
			}
			manager := NewCache(nil, &exitCloseDriver{Memory: driver.NewMemory(), close: next})
			if err := manager.RegisterStore("other", &exitCloseDriver{Memory: driver.NewMemory(), close: next}); err != nil {
				t.Fatal(err)
			}
			value, resumed := observe(func() { _ = manager.Close() })
			if value != want || resumed != wantResumed || calls != len(callbacks) {
				t.Fatalf("多重异常偏离原生展开: got=(%v,%t) want=(%v,%t) calls=%d", value, resumed, want, wantResumed, calls)
			}
			err := manager.Close()
			failures, ok := err.(interface{ Unwrap() []error })
			if !ok || len(failures.Unwrap()) != len(callbacks) || !errors.Is(err, cleanup.ErrAborted) {
				t.Errorf("重复关闭未发布两次异常: %v", err)
			}
		})
	}
}
