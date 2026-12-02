package db

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/cleanup"
)

// Manager 管理不可静默覆盖的命名连接，并提供幂等关闭生命周期。
type Manager struct {
	defaultName     string
	connections     map[string]*DB
	factories       map[string]*lazyConnectionFactory
	handles         map[ConnectionID]*managedConnection
	discarding      map[ConnectionID]*managedConnection
	lock            sync.RWMutex
	closed          bool
	initErr         error
	factoryClosing  chan struct{}
	factoryWG       sync.WaitGroup
	pendingCloseErr error
	closeOnce       sync.Once
	closeErr        error
}

// ConnectionFactory 延迟创建无需解析其他命名连接的叶连接。
type ConnectionFactory func() (*DB, error)

type lazyConnectionFactory struct {
	build   ConnectionFactory
	resolve func(ConnectionResolver) (*DB, error)
	active  *lazyConnectionAttempt
}

type lazyConnectionAttempt struct {
	name       string
	waiting    map[*lazyConnectionAttempt]int
	done       chan struct{}
	connection *DB
	err        error
}

// wait 等待工厂发布结果。若管理器开始关闭，已发布的结果优先，其余等待者立即退出。
func (attempt *lazyConnectionAttempt) wait(closing <-chan struct{}) (*DB, error) {
	return attempt.waitContext(context.Background(), closing, nil)
}

func (attempt *lazyConnectionAttempt) waitContext(ctx context.Context, closing, expired <-chan struct{}) (*DB, error) {
	var abandoned error
	select {
	case <-attempt.done:
		return attempt.connection, attempt.err
	case <-closing:
		abandoned = ErrDatabaseManagerClosed
	case <-expired:
		abandoned = ErrConnectionResolverExpired
	case <-ctx.Done():
		abandoned = ctx.Err()
	}
	select {
	case <-attempt.done:
		return attempt.connection, attempt.err
	default:
		return nil, abandoned
	}
}

// ValidateConnectionName 校验应用配置使用的命名连接标识。
func ValidateConnectionName(name string) error {
	if !connectorNamePattern.MatchString(name) {
		return fmt.Errorf("%w: %q", ErrInvalidConnectionName, name)
	}
	return nil
}

// NewManager 创建数据库连接管理器；非法默认名称会在首次操作时显式返回。
func NewManager(defaultName string) *Manager {
	manager := &Manager{
		defaultName:    defaultName,
		connections:    make(map[string]*DB),
		factories:      make(map[string]*lazyConnectionFactory),
		handles:        make(map[ConnectionID]*managedConnection),
		factoryClosing: make(chan struct{}),
	}
	if err := ValidateConnectionName(defaultName); err != nil {
		manager.initErr = err
	}
	return manager
}

// Add 注册命名连接，拒绝非法依赖、重复名称和关闭后写入。
func (m *Manager) Add(name string, connection *DB) error {
	return m.addConnection(name, connection, false)
}

// RegisterFactory 注册叶工厂。需要其他命名连接的工厂请通过 RegisterFactoryWithResolver 声明依赖。
// 并发首次访问只执行一次工厂并共享结果，失败后可重试。工厂返回的非空连接交由管理器接收或回收。
// 若管理器开始关闭时工厂尚未发布结果，等待该结果的调用者可返回 ErrDatabaseManagerClosed。
func (m *Manager) RegisterFactory(name string, factory ConnectionFactory) error {
	return m.registerFactory(name, &lazyConnectionFactory{build: factory})
}

// RegisterFactoryWithResolver 注册可在本次构建期间按需解析依赖的工厂。
// 依赖须经传入的解析器访问；工厂可将它交给协作的 goroutine，回调返回后失效。
// 工厂返回的非空连接交由管理器接收或回收；已经托管的依赖继续归属原管理器。
func (m *Manager) RegisterFactoryWithResolver(name string, factory func(ConnectionResolver) (*DB, error)) error {
	return m.registerFactory(name, &lazyConnectionFactory{resolve: factory})
}

func (m *Manager) registerFactory(name string, factory *lazyConnectionFactory) error {
	if m == nil {
		return ErrDatabaseUnavailable
	}
	if err := ValidateConnectionName(name); err != nil {
		return err
	}
	if factory.build == nil && factory.resolve == nil {
		return ErrDatabaseUnavailable
	}
	m.lock.Lock()
	defer m.lock.Unlock()
	if m.initErr != nil {
		return m.initErr
	}
	if m.closed {
		return ErrDatabaseManagerClosed
	}
	if _, exists := m.connections[name]; exists {
		return fmt.Errorf("%w: %s", ErrDuplicateConnection, name)
	}
	if _, exists := m.factories[name]; exists {
		return fmt.Errorf("%w: %s", ErrDuplicateConnection, name)
	}
	m.factories[name] = factory
	return nil
}

func (m *Manager) addConnection(name string, connection *DB, fromFactory bool) error {
	if m == nil {
		return ErrDatabaseUnavailable
	}
	if err := ValidateConnectionName(name); err != nil {
		return err
	}
	if connection == nil {
		return ErrDatabaseUnavailable
	}
	var identity ConnectionID
	if err := connection.WithConnection(func(backend Connection) error {
		identity = backend.ConnectionID()
		if identity == "" {
			return fmt.Errorf("%w: connection identity cannot be empty", ErrInvalidDatabaseConfig)
		}
		return nil
	}); err != nil {
		return err
	}
	candidateHandle, err := connection.managedConnectionHandle()
	if err != nil {
		return err
	}
	m.lock.Lock()
	defer m.lock.Unlock()
	if m.initErr != nil {
		return m.initErr
	}
	if m.closed {
		return ErrDatabaseManagerClosed
	}
	if _, exists := m.connections[name]; exists {
		return fmt.Errorf("%w: %s", ErrDuplicateConnection, name)
	}
	if _, exists := m.factories[name]; exists && !fromFactory {
		return fmt.Errorf("%w: %s", ErrDuplicateConnection, name)
	}
	handle, exists := m.handles[identity]
	if m.discarding[identity] != nil {
		return ErrDatabaseClosed
	}
	if !exists {
		handle = candidateHandle
	}
	if err := connection.attachManagedConnection(handle); err != nil {
		return err
	}
	if !exists {
		m.handles[identity] = handle
	}
	m.connections[name] = connection
	return nil
}

// Default 返回默认连接并显式区分配置错误、关闭和缺失。
func (m *Manager) Default() (*DB, error) {
	if m == nil {
		return nil, ErrDatabaseUnavailable
	}
	return m.Connection(m.defaultName)
}

// Connection 返回指定名称的连接。
func (m *Manager) Connection(name string) (*DB, error) {
	return m.connection(context.Background(), name, nil)
}

func (m *Manager) connection(ctx context.Context, name string, origin *factoryOrigin) (*DB, error) {
	if m == nil {
		return nil, ErrDatabaseUnavailable
	}
	if err := ValidateConnectionName(name); err != nil {
		return nil, err
	}
	m.lock.RLock()
	connection, registered, err := m.lookupLocked(name, origin)
	if registered == nil {
		m.lock.RUnlock()
		return connection, err
	}
	if active := registered.active; active != nil && origin == nil {
		m.lock.RUnlock()
		return active.wait(m.factoryClosing)
	}
	m.lock.RUnlock()

	// 写锁内复核连接与在途构建，保证并发首访只启动一个工厂。
	m.lock.Lock()
	connection, registered, err = m.lookupLocked(name, origin)
	if registered == nil {
		m.lock.Unlock()
		return connection, err
	}
	attempt := registered.active
	start := attempt == nil
	if start {
		attempt = &lazyConnectionAttempt{name: name, done: make(chan struct{})}
	}
	if origin != nil {
		if err := origin.attempt.addDependency(attempt); err != nil {
			m.lock.Unlock()
			return nil, err
		}
	}
	if start {
		registered.active = attempt
		m.factoryWG.Add(1)
	}
	m.lock.Unlock()

	if origin == nil {
		if start {
			return m.buildConnection(name, registered, attempt, false)
		}
		return attempt.wait(m.factoryClosing)
	}
	defer origin.releaseDependency(attempt)
	if start {
		// 请求方可以取消等待，工厂结果由管理器发布，关闭阶段等待实际结束。
		go m.buildConnection(name, registered, attempt, true)
	}
	return attempt.waitContext(ctx, m.factoryClosing, origin.expired)
}

// lookupLocked 在读写锁下共用同一准入规则；命中已发布连接也必须先校验工厂身份。
func (m *Manager) lookupLocked(name string, origin *factoryOrigin) (*DB, *lazyConnectionFactory, error) {
	if origin != nil {
		select {
		case <-origin.expired:
			return nil, nil, ErrConnectionResolverExpired
		default:
		}
	}
	if m.initErr != nil {
		return nil, nil, m.initErr
	}
	if m.closed {
		return nil, nil, ErrDatabaseManagerClosed
	}
	if connection := m.connections[name]; connection != nil {
		return connection, nil, nil
	}
	if registered := m.factories[name]; registered != nil {
		return nil, registered, nil
	}
	return nil, nil, fmt.Errorf("%w: %s", ErrConnectionNotFound, name)
}

// buildConnection 在工厂的原协程中结算结果；只在管理器启动的协程中接收驱动的 panic。
func (m *Manager) buildConnection(name string, registered *lazyConnectionFactory, attempt *lazyConnectionAttempt, worker bool) (connection *DB, err error) {
	returned := false
	defer func() {
		defer m.factoryWG.Done()
		if !returned {
			connection = nil
			err = errors.Join(fmt.Errorf("创建数据库连接 %q 失败: %w", name, ErrConnectionFactoryAborted), err)
			if worker {
				// 结果发布期间不能调用扩展对象的 Error 或 String 方法。
				err = errors.Join(err, driverPanicCause(recover()))
			}
		}
		m.lock.Lock()
		defer m.lock.Unlock()
		if registered.active == attempt {
			registered.active = nil
		}
		attempt.connection = connection
		attempt.err = err
		close(attempt.done)
	}()
	connection, err = m.callFactory(registered, attempt)
	connection = m.acceptFactoryConnection(name, connection, &err, worker)
	// 格式化错误可能调用第三方 Error/Format，必须在结果结算之前完成。
	if err != nil {
		cause := err
		err = nil
		err = fmt.Errorf("创建数据库连接 %q 失败: %w", name, cause)
	}
	returned = true
	return connection, err
}

// 工厂交还的候选由本次租约接收。挂载失败或驱动异常退出时，先归还未发布的候选，再唤醒等待者。
func (m *Manager) acceptFactoryConnection(name string, candidate *DB, result *error, worker bool) (published *DB) {
	if candidate == nil {
		if *result == nil {
			*result = ErrDatabaseUnavailable
		}
		return nil
	}
	defer func() {
		if published != nil {
			return
		}
		err := cleanup.Call(func() error { return m.DiscardUnregistered(candidate) }, func(bool) {
			*result = errors.Join(*result, ErrConnectionCloseAborted)
		})
		if err != nil {
			*result = errors.Join(*result, err)
		}
	}()
	if *result == nil && worker {
		// 先记录挂载故障，避免同一候选的关闭回调异常退出时覆盖原始 panic。
		*result = cleanup.Catch(func() error { return m.addConnection(name, candidate, true) }, func(cause any) error {
			return errors.Join(ErrConnectionFactoryAborted, driverPanicCause(cause))
		})
	} else if *result == nil {
		*result = m.addConnection(name, candidate, true)
	}
	if *result != nil {
		return nil
	}
	return candidate
}

func driverPanicCause(value any) error {
	switch cause := value.(type) {
	case error:
		return cause
	case string:
		return errors.New(cause)
	default:
		return nil
	}
}

func callConnectionFactorySafely(factory ConnectionFactory) (connection *DB, err error) {
	err = cleanup.Catch(func() error {
		var buildErr error
		connection, buildErr = factory()
		return buildErr
	}, func(recovered any) error {
		connection = nil
		return fmt.Errorf("数据库连接工厂 panic: %v", recovered)
	})
	return connection, err
}

// Close 唤醒等待惰性连接的调用者，关闭每个唯一 DB，并等待在途工厂实际退出。
// 关闭错误聚合后向所有并发调用返回相同结果。
func (m *Manager) Close() error {
	if m == nil {
		return nil
	}
	m.closeOnce.Do(func() {
		m.lock.Lock()
		m.closed = true
		if m.factoryClosing != nil {
			close(m.factoryClosing)
		}
		names := make([]string, 0, len(m.connections))
		for name := range m.connections {
			names = append(names, name)
		}
		sort.Strings(names)
		connections := make([]*DB, 0, len(names))
		seen := make(map[*DB]bool, len(names))
		for _, name := range names {
			connection := m.connections[name]
			if connection == nil || seen[connection] {
				continue
			}
			seen[connection] = true
			connections = append(connections, connection)
		}
		handles := make([]*managedConnection, 0, len(m.handles))
		for _, handle := range m.handles {
			if handle != nil {
				handles = append(handles, handle)
			}
		}
		m.lock.Unlock()

		var result error
		for _, connection := range connections {
			connection.markClosed()
		}
		// 已准入的工厂可能交回托管连接的别名，必须先接收这些租约再开始物理关闭。
		m.factoryWG.Wait()
		defer func() {
			m.lock.RLock()
			m.closeErr = errors.Join(result, m.pendingCloseErr)
			m.lock.RUnlock()
		}()
		closeManagedConnections(handles, &result)
	})
	return m.closeErr
}
