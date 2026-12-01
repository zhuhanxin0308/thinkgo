package framework

import (
	"errors"
	"sync/atomic"
	"testing"

	namesake "github.com/zhuhanxin0308/thinkgo/v3/testdata/serviceidentity"
)

type NamesakeService struct{}

func (*NamesakeService) Register() {}

func TestApplicationServiceLookupForFunctionLocalTypes(t *testing.T) {
	first := func() any {
		type Local struct{ NamesakeService }
		return &Local{}
	}()
	second := func() any {
		type Local struct{ NamesakeService }
		return &Local{}
	}()
	app := &App{}
	for _, service := range []any{first, second} {
		if err := app.Register(service); err != nil {
			t.Fatal(err)
		}
	}
	if app.GetService(first) != first || app.GetService(second) != second {
		t.Fatal("函数内的不同命名类型仍应按实例类型区分")
	}
	if got := app.GetService("*framework.Local"); got != first {
		t.Fatalf("兼容短名未选中首个注册的函数局部类型: %T", got)
	}
	if got := app.GetService("*github.com/zhuhanxin0308/thinkgo/v3.Local"); got != nil {
		t.Fatalf("完整路径无法区分函数局部类型，却选中了 %T", got)
	}
}

func TestApplicationServiceLookupByImportPath(t *testing.T) {
	const root = "*github.com/zhuhanxin0308/thinkgo/v3.NamesakeService"
	const child = "*github.com/zhuhanxin0308/thinkgo/v3/testdata/serviceidentity.NamesakeService"
	const short = "*framework.NamesakeService"
	local, other := &NamesakeService{}, &namesake.NamesakeService{}
	for _, order := range [][]any{{local, other}, {other, local}} {
		app := &App{}
		if err := app.Register(order[0]); err != nil {
			t.Fatal(err)
		}
		if app.GetService(short) != order[0] {
			t.Fatal("唯一的短名称应继续命中")
		}
		if err := app.Register(order[1]); err != nil {
			t.Fatal(err)
		}
		for key, want := range map[any]any{root: local, child: other, local: local, other: other, short: order[0]} {
			if got := app.GetService(key); got != want {
				t.Errorf("查询 %v 得到 %T，期望 %T", key, got, want)
			}
		}
	}
}

type copyableApplicationService struct {
	Service
	registeredWith *App
	closedWith     *App
}

func (service *copyableApplicationService) Register() { service.registeredWith = service.App() }
func (service *copyableApplicationService) Shutdown() { service.closedWith = service.App() }

func TestApplicationServiceRegisteredValueCopyHasIndependentLifecycle(t *testing.T) {
	first, second := &App{}, &App{}
	original := &copyableApplicationService{}
	if err := first.Register(original); err != nil {
		t.Fatal(err)
	}
	copyOfService := *original
	if copyOfService.App() != first {
		t.Fatal("副本应保留复制时的应用")
	}
	if err := second.Register(&copyOfService); err != nil {
		t.Fatalf("另一应用不能注册独立业务副本: %v", err)
	}
	if original.App() != first || original.registeredWith != first ||
		copyOfService.App() != second || copyOfService.registeredWith != second {
		t.Fatal("副本注册改变了原服务的归属或回调")
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if original.closedWith != nil || copyOfService.closedWith != second {
		t.Fatal("副本的关闭影响原服务生命周期")
	}
	if err := first.Close(); err != nil || original.closedWith != first {
		t.Fatalf("原服务没有从其所属应用关闭: %v", err)
	}
}

type ownedApplicationService struct {
	Service
	register func() error
	boots    atomic.Int32
	closes   atomic.Int32
}

func (service *ownedApplicationService) Register() error {
	if service.register != nil {
		return service.register()
	}
	return nil
}

func (service *ownedApplicationService) Boot()     { service.boots.Add(1) }
func (service *ownedApplicationService) Shutdown() { service.closes.Add(1) }

func TestApplicationServiceOwnershipDuringRegistration(t *testing.T) {
	first, second := &App{}, &App{}
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	service := &ownedApplicationService{register: func() error {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		return nil
	}}
	registered := make(chan error, 1)
	go func() { registered <- first.Register(service) }()
	<-entered
	secondErr := second.Register(service)
	close(release)
	if firstErr := <-registered; firstErr != nil || secondErr == nil || calls.Load() != 1 ||
		service.App() != first || first.GetService(service) != service || second.GetService(service) != nil {
		t.Fatalf("共享实例的归属或注册次数错误: first=%v second=%v calls=%d", firstErr, secondErr, calls.Load())
	}
	independent := &ownedApplicationService{}
	if err := second.Register(independent); err != nil || independent.App() != second {
		t.Fatalf("其他应用仍应能注册独立实例: %v", err)
	}
	for _, app := range []*App{first, second} {
		if err := app.BootProviders(); err != nil {
			t.Fatal(err)
		}
		if err := app.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if service.boots.Load() != 1 || service.closes.Load() != 1 || independent.boots.Load() != 1 || independent.closes.Load() != 1 {
		t.Fatal("每个应用只能执行自己拥有的实例生命周期")
	}
}

func TestApplicationServiceOwnershipReleasedAfterFailure(t *testing.T) {
	failure := errors.New("缺少配置")
	service := &ownedApplicationService{register: func() error { return failure }}
	if err := (&App{}).Register(service); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	service.register = nil
	app := &App{}
	if err := app.Register(service); err != nil || service.App() != app {
		t.Fatalf("失败的注册应允许由其他应用重试: %v", err)
	}
}

type additionalOwnedService struct{ *ownedApplicationService }

type pointerBaseApplicationService struct{ *Service }

func (*pointerBaseApplicationService) Register() {}

func TestApplicationServiceCopiedPointerBaseSharesOwnership(t *testing.T) {
	first, second := &App{}, &App{}
	original := &pointerBaseApplicationService{Service: &Service{}}
	if err := first.Register(original); err != nil {
		t.Fatal(err)
	}
	copyOfService := *original
	if err := second.Register(&copyOfService); !errors.Is(err, ErrInvalidProvider) ||
		copyOfService.App() != first || second.GetService(&copyOfService) != nil {
		t.Fatalf("复制嵌入指针的业务对象不应移交仍在使用的基类: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := second.Register(&copyOfService); err != nil || original.App() != second {
		t.Fatalf("原生命周期结束后共享基类应可移交: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestApplicationServiceSharedBaseReleasedAfterLastShutdown(t *testing.T) {
	first, second := &App{}, &App{}
	original := &ownedApplicationService{}
	for _, service := range []any{original, &additionalOwnedService{original}} {
		if err := first.Register(service); err != nil {
			t.Fatal(err)
		}
	}
	if err := first.Register(&ownedApplicationService{}, true); err != nil {
		t.Fatal(err)
	}
	if err := second.Register(original); !errors.Is(err, ErrInvalidProvider) || original.App() != first {
		t.Fatalf("启用同一基类的另一个服务仍属于原应用: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if original.App() != first {
		t.Fatal("关闭后应保留最近一次成功注册的应用")
	}
	failure := errors.New("新应用缺少配置")
	original.register = func() error { return failure }
	if err := second.Register(original); !errors.Is(err, failure) || original.App() != first {
		t.Fatalf("移交失败应保留上一次成功归属: %v", err)
	}
	original.register = nil
	third := &App{}
	if err := third.Register(original); err != nil || original.App() != third {
		t.Fatalf("最后一个关闭回调结束后应能移交: %v", err)
	}
}
