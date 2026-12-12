package framework

import (
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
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
