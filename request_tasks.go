package framework

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	defaultRequestTaskShutdownTimeout = 5 * time.Second
	operationalRequestTaskCapacity    = 16
)

var (
	// ErrRequestTaskCapacity 表示请求与后台收尾共用的有限容量已经耗尽。
	ErrRequestTaskCapacity = errors.New("请求生命周期容量已满")
	// ErrRequestTasksPending 表示停机预算内仍有任务使用应用依赖，关闭可在任务结束后重试。
	ErrRequestTasksPending = errors.New("仍有请求生命周期任务未完成")
)

// RequestTasksSnapshot 暴露实际存活任务和累计拒绝、完成、停机超时数量。
type RequestTasksSnapshot struct {
	ReservedBodyBytes int64
	Active            int
	Operational       int
	Completed         uint64
	Rejected          uint64
	ShutdownTimeouts  uint64
}

type requestTaskRegistry struct {
	mu       sync.Mutex
	snapshot RequestTasksSnapshot
	idle     chan struct{}
	// 以每批首个在途任务的预算为基准；仅其他预算需要计数，均由 mu 保护。
	primaryBudget time.Duration
	extraBudgets  map[time.Duration]int
}

// RequestTask 绑定请求执行和真实收尾的同一租约。复制句柄后调用 Release 也只归还一次。
type RequestTask struct {
	registry    *requestTaskRegistry
	bodyBytes   int64
	operational bool
	timeout     time.Duration
	released    *bool // 仅在 registry.mu 内访问，句柄副本共享同一标记。
}

// AcquireRequestTask 在进入业务前预约一个有限槽位，收尾超时不会提前归还槽位。
func (app *App) AcquireRequestTask(capacity int, shutdownTimeout time.Duration) (*RequestTask, error) {
	return app.AcquireRequestTaskWithOptions(RequestTaskOptions{Capacity: capacity, ShutdownTimeout: shutdownTimeout})
}

// AcquireOperationalRequestTask 为框架运维端点提供独立的有限容量，仍然参与相同的停机屏障。
func (app *App) AcquireOperationalRequestTask(shutdownTimeout time.Duration) (*RequestTask, error) {
	return app.AcquireRequestTaskWithOptions(RequestTaskOptions{Operational: true, ShutdownTimeout: shutdownTimeout})
}

// RequestTaskOptions 描述一次准入的并发和请求体预算。无请求体的任务不占用字节。
type RequestTaskOptions struct {
	Capacity        int
	ShutdownTimeout time.Duration
	Operational     bool
	BodyBytes       int64
	BodyBudget      int64
}

// AcquireRequestTaskWithOptions 在同一把锁下同时预留请求槽和字节，任一不足时均不占用。
// 运维请求有独立槽位，仍与业务请求共享应用的字节预算。
func (app *App) AcquireRequestTaskWithOptions(options RequestTaskOptions) (*RequestTask, error) {
	capacity, timeout, operational := options.Capacity, options.ShutdownTimeout, options.Operational
	if operational {
		capacity = operationalRequestTaskCapacity
	}
	if options.BodyBytes < 0 || options.BodyBudget < 0 {
		return nil, fmt.Errorf("请求体字节数和总预算不得为负")
	}
	if app == nil {
		return nil, ErrNilApplication
	}
	if capacity <= 0 || timeout <= 0 {
		return nil, fmt.Errorf("请求任务容量和关闭预算必须为正数")
	}
	registry := &app.lifecycle.tasks
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if app.lifecycle.admissionClosed.Load() {
		registry.snapshot.Rejected++
		return nil, ErrApplicationClosed
	}
	active := registry.snapshot.Active - registry.snapshot.Operational
	if operational {
		active = registry.snapshot.Operational
	}
	if active >= capacity || options.BodyBytes > 0 && options.BodyBytes > options.BodyBudget-registry.snapshot.ReservedBodyBytes {
		registry.snapshot.Rejected++
		return nil, ErrRequestTaskCapacity
	}
	if registry.snapshot.Active == 0 {
		registry.primaryBudget = timeout
	} else if timeout != registry.primaryBudget {
		if registry.extraBudgets == nil {
			registry.extraBudgets = make(map[time.Duration]int)
		}
		registry.extraBudgets[timeout]++
	}
	registry.snapshot.Active++
	registry.snapshot.ReservedBodyBytes += options.BodyBytes
	if operational {
		registry.snapshot.Operational++
	}
	// 句柄和本次准入的归还标记共用一次分配，所有副本指向同一标记。
	var lease struct {
		task     RequestTask
		released bool
	}
	lease.task = RequestTask{registry: registry, bodyBytes: options.BodyBytes, operational: operational, timeout: timeout, released: &lease.released}
	return &lease.task, nil
}

// Release 只在业务执行和全部后台清理实际返回之后归还容量。
func (task *RequestTask) Release() {
	if task == nil || task.registry == nil {
		return
	}
	registry := task.registry
	registry.mu.Lock()
	defer registry.mu.Unlock()
	if *task.released {
		return
	}
	*task.released = true
	registry.snapshot.Active--
	registry.snapshot.ReservedBodyBytes -= task.bodyBytes
	if task.timeout != registry.primaryBudget {
		if n := registry.extraBudgets[task.timeout]; n == 1 {
			delete(registry.extraBudgets, task.timeout)
		} else {
			registry.extraBudgets[task.timeout] = n - 1
		}
	}
	if task.operational {
		registry.snapshot.Operational--
	}
	registry.snapshot.Completed++
	if registry.snapshot.Active == 0 && registry.idle != nil {
		close(registry.idle)
		registry.idle = nil
	}
}

// RequestTaskSnapshot 返回当前应用的并发安全观测快照。
func (app *App) RequestTaskSnapshot() RequestTasksSnapshot {
	if app == nil {
		return RequestTasksSnapshot{}
	}
	registry := &app.lifecycle.tasks
	registry.mu.Lock()
	defer registry.mu.Unlock()
	return registry.snapshot
}

// WaitRequestTasks 等待实际任务排空，不关闭服务接收入口。
func (app *App) WaitRequestTasks(ctx context.Context) error {
	if app == nil {
		return ErrNilApplication
	}
	if ctx == nil {
		return ErrInvalidContainerResolutionContext
	}
	registry := &app.lifecycle.tasks
	registry.mu.Lock()
	if registry.snapshot.Active == 0 {
		registry.mu.Unlock()
		return nil
	}
	if registry.idle == nil {
		registry.idle = make(chan struct{})
	}
	idle := registry.idle
	registry.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		// 取消与排空可能同时就绪。只复查本次等待的信号，下一代新任务不延长旧等待。
		registry.mu.Lock()
		select {
		case <-idle:
			registry.mu.Unlock()
			return nil
		default:
		}
		active := registry.snapshot.Active
		registry.mu.Unlock()
		return fmt.Errorf("%w: active=%d: %w", ErrRequestTasksPending, active, ctx.Err())
	}
}

// drainRequestTasksForClose 先封闭整个应用集合，再以共同预算排空，避免部分关闭破坏重试入口。
func (app *App) drainRequestTasksForClose() error {
	// 注册锁同时保护目录指针的发布，先封闭注册可避免排空快照之后出现全新目录。
	app.closeApplicationRegistration()
	applications := []*App{app}
	if catalog := app.applicationCatalog; catalog != nil {
		catalog.lock.Lock()
		// BuildApplications 全程持有同一目录锁；尚未开始的构造必须永久拒绝。
		if !catalog.built {
			catalog.built = true
			catalog.buildErr = errors.Join(catalog.buildErr, ErrApplicationClosed)
		}
		for _, candidate := range catalog.applications {
			if candidate != nil && candidate != app {
				applications = append(applications, candidate)
			}
		}
		catalog.lock.Unlock()
	}
	var timeout time.Duration
	for _, candidate := range applications {
		registry := &candidate.lifecycle.tasks
		registry.mu.Lock()
		candidate.lifecycle.lock.Lock()
		candidate.lifecycle.admissionClosed.Store(true)
		candidate.lifecycle.lock.Unlock()
		// 只采集仍在途的租约预算，避免最后接纳或历史任务支配关闭窗口。
		primaryActive := registry.snapshot.Active
		for budget, count := range registry.extraBudgets {
			primaryActive -= count
			timeout = max(timeout, budget)
		}
		if primaryActive > 0 {
			timeout = max(timeout, registry.primaryBudget)
		}
		registry.mu.Unlock()
	}
	if timeout <= 0 {
		timeout = defaultRequestTaskShutdownTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var waitErr error
	for _, candidate := range applications {
		if err := candidate.WaitRequestTasks(ctx); err != nil {
			registry := &candidate.lifecycle.tasks
			registry.mu.Lock()
			registry.snapshot.ShutdownTimeouts++
			registry.mu.Unlock()
			waitErr = errors.Join(waitErr, err)
		}
		if candidate != app && candidate.lifecycle.ownedLifecycleInUse() {
			waitErr = errors.Join(waitErr, ErrApplicationRunning)
		}
	}
	return waitErr
}

// ownedLifecycleInUse 在子应用封闭后检查先前获准的运行、转换或关闭，避免根释放子回调仍依赖的资源。
func (lifecycle *appLifecycle) ownedLifecycleInUse() bool {
	if !lifecycle.closeLock.TryLock() {
		return true
	}
	defer lifecycle.closeLock.Unlock()
	if !lifecycle.transitionLock.TryLock() {
		return true
	}
	defer lifecycle.transitionLock.Unlock()
	lifecycle.lock.Lock()
	defer lifecycle.lock.Unlock()
	return lifecycle.running
}
