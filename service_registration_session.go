package framework

import (
	"errors"
	"fmt"
	"sync"
)

var (
	// ErrServiceRegistrationSessionRequired 表示迟到注册或替换必须迁移旧回调，不能直接写入根容器。
	ErrServiceRegistrationSessionRequired = errors.New("此注册需要显式 ServiceRegistration 会话")
	// ErrServiceRegistrationSessionClosed 表示会话已离开回调，不能再次使用。
	ErrServiceRegistrationSessionClosed = errors.New("服务注册会话已经结束")
)

// ServiceRegistration 是单次 Register 或 Initialize 回调的同步装配入口。
// 会话不是临时容器：通过它登记的业务绑定只在候选提交后才可解析。
// 不得保留会话或在其他协程中使用；回调返回后所有副本一并失效。
// 框架内置服务不在这个业务绑定事务内，应由应用宿主明确装配。
type ServiceRegistration struct{ state *serviceRegistrationScope }

type serviceRegistrationScope struct {
	mu        sync.Mutex
	done      chan struct{}
	active    bool
	app       *App
	phaseHeld bool
	writes    *serviceBindingWrites
}

type stagedBusinessBinding struct {
	name     string
	binding  binding
	instance bool
}
type serviceBindingWrites []stagedBusinessBinding

func runServiceRegistration(app *App, phaseHeld bool, writes *serviceBindingWrites, fn func(*ServiceRegistration) error) error {
	scope := &serviceRegistrationScope{app: app, phaseHeld: phaseHeld, writes: writes, active: true}
	defer func() {
		scope.mu.Lock()
		scope.active = false
		done := scope.done
		scope.mu.Unlock()
		if done != nil {
			<-done
		}
		scope.mu.Lock()
		scope.app = nil
		scope.writes = nil
		scope.mu.Unlock()
	}()
	return fn(&ServiceRegistration{state: scope})
}

func (s *ServiceRegistration) use(fn func(*serviceRegistrationScope) error) error {
	if s == nil || s.state == nil {
		return ErrServiceRegistrationSessionClosed
	}
	scope := s.state
	scope.mu.Lock()
	if !scope.active {
		scope.mu.Unlock()
		return ErrServiceRegistrationSessionClosed
	}
	if scope.done != nil {
		scope.mu.Unlock()
		return ErrApplicationServiceRegistrationInProgress
	}
	scope.done = make(chan struct{})
	scope.mu.Unlock()
	defer func() { scope.mu.Lock(); close(scope.done); scope.done = nil; scope.mu.Unlock() }()
	return fn(scope)
}

// Register 同步注册业务服务依赖。子服务使用独立写集，成功返回时已按当前阶段发布。
func (s *ServiceRegistration) Register(service any, force ...bool) error {
	return s.use(func(scope *serviceRegistrationScope) error {
		if _, native := service.(ServiceProvider); native {
			return fmt.Errorf("%w: 会话只接受业务服务，原生 Provider 由宿主注册", ErrInvalidProvider)
		}
		return scope.app.registerApplicationService(service, scope.phaseHeld, force...)
	})
}

// Instance 将显式业务实例加入本次写集。
func (s *ServiceRegistration) Instance(name string, instance any) error {
	return s.stage(name, instance, Singleton, true)
}

// Bind 将业务单例工厂加入本次写集。
func (s *ServiceRegistration) Bind(name string, concrete any) error {
	return s.stage(name, concrete, Singleton, false)
}

// BindFactory 将非共享业务工厂加入本次写集。
func (s *ServiceRegistration) BindFactory(name string, concrete any) error {
	return s.stage(name, concrete, Factory, false)
}

// BindScoped 将作用域业务工厂加入本次写集，每个作用域在发布后才开始解析。
func (s *ServiceRegistration) BindScoped(name string, concrete any) error {
	return s.stage(name, concrete, Scoped, false)
}

func (s *ServiceRegistration) stage(name string, concrete any, lifetime LifecycleType, instance bool) error {
	return s.use(func(scope *serviceRegistrationScope) error {
		if err := validateServiceName(ServiceName(name)); err != nil {
			return err
		}
		if _, managed := managedServiceType(name); managed {
			return fmt.Errorf("%w: %s", ErrProtectedServiceMutation, name)
		}
		b := binding{concrete: concrete, lifecycle: lifetime}
		if !instance {
			b.factory = compileFactoryPlan(concrete)
		}
		*scope.writes = append(*scope.writes, stagedBusinessBinding{name, b, instance})
		return nil
	})
}

// commit 将本次候选的全部键和注册记录置于同一发布边界。不拷贝根容器、不影响无关并发写入。
func (writes serviceBindingWrites) commit(app *App, publish func()) error {
	if len(writes) == 0 {
		publish()
		return nil
	}
	container, err := app.ownedContainer()
	if err != nil {
		return err
	}
	app.serviceMutationMu.Lock()
	defer app.serviceMutationMu.Unlock()
	if err := app.containerMutationTargetError(container); err != nil {
		return err
	}
	state := container.sharedState()
	state.lock.Lock()
	defer state.lock.Unlock()
	for _, change := range writes {
		b := change.binding
		b.generation = state.nextSequenceLocked()
		state.bindings[change.name] = b
		delete(state.building, change.name)
		if change.instance {
			state.instances[change.name] = b.concrete
		} else {
			delete(state.instances, change.name)
		}
	}
	publish()
	return nil
}
