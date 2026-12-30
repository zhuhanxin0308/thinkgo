package framework

import (
	"errors"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/cache"
	cacheDriver "github.com/zhuhanxin0308/thinkgo/v3/cache/driver"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/cleanup"
)

type ownedApplicationService struct {
	Service
	register func(*App) error
	stop     func(*App)
}

func (service *ownedApplicationService) Register(*ServiceRegistration) error {
	if service.register != nil {
		return service.register(service.App())
	}
	return nil
}

func (service *ownedApplicationService) Shutdown() {
	if service.stop != nil {
		service.stop(service.App())
	}
}

func TestApplicationServiceOwnershipAcrossLiveApplications(t *testing.T) {
	first, second := newStagedServiceTestApp(t), newStagedServiceTestApp(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var registrations atomic.Int32
	shared := &ownedApplicationService{register: func(app *App) error {
		registrations.Add(1)
		if app == first {
			close(entered)
			<-release
		}
		return nil
	}}
	registered := make(chan error, 1)
	go func() { registered <- first.Register(shared) }()
	<-entered
	conflict := second.Register(shared)
	ownerDuringRegister := shared.App()
	close(release)
	if err := <-registered; err != nil {
		t.Fatal(err)
	}
	if !errors.Is(conflict, ErrInvalidProvider) || ownerDuringRegister != first || registrations.Load() != 1 {
		t.Fatalf("在途回调的服务归属已改变：错误=%v 注册次数=%d", conflict, registrations.Load())
	}
	if err := second.Register(shared); !errors.Is(err, ErrInvalidProvider) || second.GetService(shared) != nil || second.StartupError() != nil {
		t.Fatalf("另一活跃应用不应取得共享对象，且应允许改用独立实例：%v", err)
	}
	independent := &ownedApplicationService{}
	if err := second.Register(independent); err != nil || independent.App() != second || shared.App() != first {
		t.Fatalf("独立实例应各自持有所属应用：%v", err)
	}
	if err := second.Register(shared, true); !errors.Is(err, ErrInvalidProvider) || second.GetService(shared) != independent {
		t.Fatalf("强制替换不能夺取另一应用的服务：%v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := second.Register(shared, true); err != nil || shared.App() != second || second.GetService(shared) != shared {
		t.Fatalf("旧应用关闭后应可重新注册：%v", err)
	}
}

func TestApplicationServiceOwnershipDuringRetirement(t *testing.T) {
	for _, replace := range []bool{false, true} {
		first, second := newStagedServiceTestApp(t), newStagedServiceTestApp(t)
		entered, release := make(chan struct{}), make(chan struct{})
		old := &ownedApplicationService{stop: func(app *App) {
			if app == first {
				close(entered)
				<-release
			}
		}}
		if err := first.Register(old); err != nil {
			t.Fatal(err)
		}
		result := make(chan error, 1)
		go func() {
			if replace {
				result <- first.Register(&ownedApplicationService{}, true)
			} else {
				result <- first.Close()
			}
		}()
		<-entered
		conflict := second.Register(old)
		current := old.App()
		close(release)
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		if !errors.Is(conflict, ErrInvalidProvider) || current != first {
			t.Errorf("旧实例仍在执行关闭回调，不应被接管：替换=%v 错误=%v", replace, conflict)
		}
		if err := second.Register(old); err != nil || old.App() != second {
			t.Errorf("退出旧生命周期后应可重新注册：替换=%v 错误=%v", replace, err)
		}
	}
}

func TestApplicationServiceOwnershipRollsBackFailedCandidate(t *testing.T) {
	for _, exit := range []bool{false, true} {
		first, second, retry := newStagedServiceTestApp(t), newStagedServiceTestApp(t), newStagedServiceTestApp(t)
		rejected := errors.New("业务注册失败")
		shared := &ownedApplicationService{register: func(app *App) error {
			if app == second {
				if exit {
					runtime.Goexit()
				}
				return rejected
			}
			return nil
		}}
		if err := first.Register(shared); err != nil {
			t.Fatal(err)
		}
		if err := first.Close(); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		var registerErr error
		go func() {
			defer close(done)
			registerErr = second.Register(shared)
		}()
		<-done
		if !exit && !errors.Is(registerErr, rejected) {
			t.Fatal(registerErr)
		}
		if second.GetService(shared) != nil || shared.App() != first {
			t.Error("新应用注册失败后不应覆盖最近成功的归属")
		}
		if err := retry.Register(shared); err != nil || shared.App() != retry {
			t.Fatalf("失败候选应可重试：%v", err)
		}
	}
}

type indirectionService struct{ Service }

type nestedApplicationService struct{ *indirectionService }

func (*nestedApplicationService) Register(*ServiceRegistration) {}

func TestApplicationServiceOwnershipKeepsIndependentValueCopies(t *testing.T) {
	first, second := newStagedServiceTestApp(t), newStagedServiceTestApp(t)
	original := &thinkPHPStyleService{}
	if err := first.Register(original); err != nil {
		t.Fatal(err)
	}
	duplicate := *original
	if err := second.Register(&duplicate); err != nil || duplicate.App() != second || original.App() != first {
		t.Fatalf("复制业务对象后应拥有独立的服务归属：%v", err)
	}
}

func TestApplicationServiceOwnershipKeepsRegistrationPanicBoundary(t *testing.T) {
	app := newStagedServiceTestApp(t)
	service := &nestedApplicationService{}
	if err := app.Register(service); !errors.Is(err, ErrProviderCallbackPanic) ||
		!errors.Is(app.StartupError(), ErrProviderCallbackPanic) || app.GetService(service) != nil {
		t.Fatalf("嵌入路径无效时应保留原注册回调错误，且不能发布服务：%v", err)
	}
}

type namedOwnershipService[T any] struct{ *Service }

func (*namedOwnershipService[T]) Register(*ServiceRegistration) {}

func TestApplicationServiceOwnershipKeepsSharedEmbeddedBaseUntilLastRetirement(t *testing.T) {
	first, second := newStagedServiceTestApp(t), newStagedServiceTestApp(t)
	base := &Service{}
	left := &namedOwnershipService[int]{base}
	right := &namedOwnershipService[string]{base}
	for _, service := range []any{left, right} {
		if err := first.Register(service); err != nil {
			t.Fatal(err)
		}
	}
	if err := first.Register(&namedOwnershipService[int]{&Service{}}, true); err != nil {
		t.Fatal(err)
	}
	if err := second.Register(left); !errors.Is(err, ErrInvalidProvider) || right.App() != first {
		t.Fatalf("只要旧应用还有服务使用同一基类，就应保留归属：%v", err)
	}
	if err := first.Register(&namedOwnershipService[string]{&Service{}}, true); err != nil {
		t.Fatal(err)
	}
	if err := second.Register(left); err != nil || left.App() != second {
		t.Fatalf("最后一个使用该基类的服务退出后应允许重新装配：%v", err)
	}
}

func TestApplicationServiceOwnershipSimultaneousRegistration(t *testing.T) {
	apps := []*App{newStagedServiceTestApp(t), newStagedServiceTestApp(t)}
	shared := &ownedApplicationService{}
	start := make(chan struct{})
	results := make(chan error, len(apps))
	for _, app := range apps {
		go func() {
			<-start
			results <- app.Register(shared)
		}()
	}
	close(start)
	var registered, rejected int
	for range apps {
		switch err := <-results; {
		case err == nil:
			registered++
		case errors.Is(err, ErrInvalidProvider):
			rejected++
		default:
			t.Fatal(err)
		}
	}
	if registered != 1 || rejected != 1 {
		t.Fatalf("同时注册应有唯一所有者：成功=%d 拒绝=%d", registered, rejected)
	}
	for _, app := range apps {
		if (app == shared.App()) != (app.GetService(shared) == shared) {
			t.Fatal("公开归属应与最终发布的应用一致")
		}
	}
}

type blockingOwnedCacheDriver struct {
	*cacheDriver.Memory
	started chan struct{}
	release chan struct{}
}

func (driver *blockingOwnedCacheDriver) Close() error {
	close(driver.started)
	<-driver.release
	return nil
}

// TestResourceRegistrationDuringClose 验证关闭尚未完成时也已经封闭服务的登记窗口。
func TestResourceRegistrationDuringClose(t *testing.T) {
	var resources serviceResources
	driver := &blockingOwnedCacheDriver{
		Memory: cacheDriver.NewMemory(), started: make(chan struct{}), release: make(chan struct{}),
	}
	instance := cache.NewCache(nil, driver)
	if err := resources.track(serviceKeyCache, instance); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() { finished <- resources.close(serviceKeyCache) }()
	<-driver.started
	registrationErr := resources.track(serviceKeyCache, instance)
	close(driver.release)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if !errors.Is(registrationErr, ErrApplicationClosed) {
		t.Fatalf("资源关闭期间仍允许重新登记: %v", registrationErr)
	}
}

// TestResourceOwnershipSurvivesBindingFailure 验证新创建资源的绑定失败后仍由应用回收。
func TestResourceOwnershipSurvivesBindingFailure(t *testing.T) {
	app := &App{}
	driver := &appRunCacheDriver{Memory: cacheDriver.NewMemory()}
	if err := app.installManagedService(serviceKeyCache, cache.NewCache(nil, driver)); !errors.Is(err, ErrServiceUnavailable) {
		t.Fatalf("缺少容器时应报告绑定失败: %v", err)
	}
	if err := app.closeServiceResources(); err != nil {
		t.Fatal(err)
	}
	if driver.closes != 1 {
		t.Fatalf("绑定失败的资源关闭次数为 %d", driver.closes)
	}
}

// TestResourceRetirementAndLateCreation 验证提前释放和关闭后的新资源都不会泄漏或重复关闭。
func TestResourceRetirementAndLateCreation(t *testing.T) {
	var resources serviceResources
	driver := &appRunCacheDriver{Memory: cacheDriver.NewMemory()}
	instance := cache.NewCache(nil, driver)
	if err := resources.track(serviceKeyCache, instance); err != nil {
		t.Fatal(err)
	}
	if err := resources.retire(instance); err != nil {
		t.Fatal(err)
	}
	if err := resources.track(serviceKeyCache, instance); !errors.Is(err, ErrServiceUnavailable) {
		t.Fatalf("已释放资源不能重新使用: %v", err)
	}
	var workers sync.WaitGroup
	for range 4 {
		workers.Go(func() {
			if err := resources.close(); err != nil {
				t.Error(err)
			}
		})
	}
	workers.Wait()
	if driver.closes != 1 {
		t.Fatalf("提前释放的资源重复关闭: %d", driver.closes)
	}
	lateDriver := &appRunCacheDriver{Memory: cacheDriver.NewMemory()}
	if err := resources.track(serviceKeyCache, cache.NewCache(nil, lateDriver)); !errors.Is(err, ErrApplicationClosed) {
		t.Fatalf("关闭后的新资源应立即回收并返回状态错误: %v", err)
	}
	if lateDriver.closes != 1 {
		t.Fatalf("关闭后的新资源泄漏: %d", lateDriver.closes)
	}
}

type lifecycleProbeCacheDriver struct {
	*cacheDriver.Memory
	action func() error
}

func (d *lifecycleProbeCacheDriver) Close() error { return d.action() }

func TestAppAttemptsEveryOwnedResourceAfterMultipleExits(t *testing.T) {
	app := NewAppUninitialized(t.TempDir())
	var calls []int
	want := errors.New("flush failed")
	var entries []*ownedServiceResource
	for i := range 3 {
		d := &lifecycleProbeCacheDriver{cacheDriver.NewMemory(), func() error {
			calls = append(calls, i)
			if i != 0 {
				runtime.Goexit()
			}
			return want
		}}
		if err := app.Instance(string(ServiceCache), cache.NewCache(nil, d)); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, app.resources.entries[len(app.resources.entries)-1])
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = app.Close(); t.Error("Goexit must unwind original worker") }()
	<-done
	if !slices.Equal(calls, []int{2, 1, 0}) || app.State() != ApplicationStateClosed {
		t.Fatalf("calls %v, state %v", calls, app.State())
	}
	err := app.Close()
	if !errors.Is(err, cleanup.ErrAborted) || !errors.Is(err, want) {
		t.Fatalf("lost shutdown failures: %v", err)
	}
	for _, entry := range entries[1:] {
		if !entry.closed.Load() || !errors.Is(entry.close(), cleanup.ErrAborted) {
			t.Fatal("entry did not preserve aborted result")
		}
	}
	if len(calls) != 3 {
		t.Fatalf("retried partial close: %v", calls)
	}
}
