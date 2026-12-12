package framework

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
)

var (
	// ErrProtectedServiceMutation 表示变更会破坏应用内置服务与字段快照的一致性。
	ErrProtectedServiceMutation = errors.New("应用内置服务不允许此变更")
	// ErrContainerOwnershipConflict 表示同一容器共享状态被错误地归属给多个应用。
	ErrContainerOwnershipConflict = errors.New("容器已经归属其他应用")
)

type containerMutationType uint8

const (
	containerMutationBind containerMutationType = iota
	containerMutationInstance
	containerMutationDelete
)

// containerMutation 描述一次不可拆分的容器变更，应用门禁据此先校验再提交。
type containerMutation struct {
	typeName     containerMutationType
	abstract     string
	concrete     interface{}
	declaredType reflect.Type
	lifecycle    LifecycleType
	internal     bool
}

// TryBind 注册单例绑定，并把归属应用的生命周期拒绝作为错误返回。
func (c *Container) TryBind(abstract string, concrete interface{}) error {
	return c.tryMutation(containerMutation{
		typeName:  containerMutationBind,
		abstract:  abstract,
		concrete:  concrete,
		lifecycle: Singleton,
	})
}

// TryBindFactory 注册工厂绑定，并把归属应用的生命周期拒绝作为错误返回。
func (c *Container) TryBindFactory(abstract string, concrete interface{}) error {
	return c.tryMutation(containerMutation{
		typeName:  containerMutationBind,
		abstract:  abstract,
		concrete:  concrete,
		lifecycle: Factory,
	})
}

// TryBindScoped 注册作用域绑定，并把归属应用的生命周期拒绝作为错误返回。
func (c *Container) TryBindScoped(abstract string, concrete interface{}) error {
	return c.tryMutation(containerMutation{
		typeName:  containerMutationBind,
		abstract:  abstract,
		concrete:  concrete,
		lifecycle: Scoped,
	})
}

// TryInstance 注册显式实例，并把归属应用的生命周期或类型拒绝作为错误返回。
func (c *Container) TryInstance(abstract string, instance interface{}) error {
	return c.tryMutation(containerMutation{
		typeName: containerMutationInstance,
		abstract: abstract,
		concrete: instance,
	})
}

// TryDelete 删除服务，并把归属应用的生命周期或内置服务保护错误返回。
func (c *Container) TryDelete(abstract string) error {
	return c.tryMutation(containerMutation{
		typeName: containerMutationDelete,
		abstract: abstract,
	})
}

func (c *Container) tryMutation(mutation containerMutation) error {
	if c == nil {
		return fmt.Errorf("容器不能为空")
	}
	state := c.sharedState()
	// 归属锁覆盖“读取 owner 到提交”的完整区间，避免容器接入应用时仍有裸写穿透。
	state.ownerLock.RLock()
	defer state.ownerLock.RUnlock()
	if state.owner != nil {
		return state.owner.applyContainerMutation(c, mutation)
	}
	c.applyMutationDirect(mutation)
	return nil
}

func (c *Container) applyMutationDirect(mutation containerMutation) {
	state := c.sharedState()
	switch mutation.typeName {
	case containerMutationBind, containerMutationInstance:
		instance := mutation.typeName == containerMutationInstance
		b := newBinding(mutation.concrete, mutation.lifecycle, instance, mutation.declaredType)
		state.lock.Lock()
		state.publishBindingLocked(mutation.abstract, b, instance)
		state.lock.Unlock()
	case containerMutationDelete:
		state.lock.Lock()
		state.removeBindingLocked(mutation.abstract)
		state.lock.Unlock()
	default:
		panic(fmt.Errorf("未知容器变更类型: %d", mutation.typeName))
	}
}

// newBinding 只分析声明，不执行工厂。泛型键的类型优先于包装函数或实例的动态类型。
func newBinding(concrete any, lifetime LifecycleType, instance bool, declared reflect.Type) binding {
	b := binding{concrete: concrete, lifecycle: lifetime, serviceType: declared}
	if !instance {
		b.factory = compileFactoryPlan(concrete)
	}
	if declared == nil {
		if b.factory != nil {
			if b.factory.outputError == nil {
				b.serviceType = b.factory.factory.Type().Out(0)
			}
		} else if typ, ok := concrete.(reflect.Type); ok && !instance {
			b.serviceType = reflect.PointerTo(typ)
		} else {
			b.serviceType = reflect.TypeOf(concrete)
		}
	}
	if b.serviceType == reflect.TypeFor[any]() {
		b.serviceType = nil
	}
	return b
}

// 普通绑定和注册会话共用发布入口，类型索引与绑定代际在同一把锁内更新。
func (state *containerState) publishBindingLocked(name string, b binding, instance bool) {
	state.removeBindingLocked(name)
	b.generation = state.nextSequenceLocked()
	state.bindings[name] = b
	if typ := b.serviceType; typ != nil {
		state.serviceNames[typ] = append(state.serviceNames[typ], name)
	}
	if instance {
		state.instances[name] = b.concrete
	}
}

func (state *containerState) removeBindingLocked(name string) {
	if typ := state.bindings[name].serviceType; typ != nil {
		names := state.serviceNames[typ]
		if len(names) == 1 {
			delete(state.serviceNames, typ)
		} else {
			i := slices.Index(names, name)
			state.serviceNames[typ] = slices.Delete(names, i, i+1)
		}
	}
	delete(state.bindings, name)
	delete(state.instances, name)
	// 旧构建与等待者仍持有原来的完成信号，旧实例无法重新发布。
	delete(state.building, name)
}

// attachApplication 把容器共享状态绑定到唯一应用；重复绑定同一应用幂等。
func (c *Container) attachApplication(app *App) error {
	if c == nil {
		return fmt.Errorf("%w: 应用容器为空", ErrServiceUnavailable)
	}
	if app == nil {
		return ErrNilApplication
	}
	state := c.sharedState()
	state.ownerLock.Lock()
	defer state.ownerLock.Unlock()
	if state.owner != nil && state.owner != app {
		return ErrContainerOwnershipConflict
	}
	state.owner = app
	return nil
}

func mustContainerMutation(err error) {
	if err != nil {
		panic(err)
	}
}
