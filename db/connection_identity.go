package db

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
)

// ConnectionID is a stable process-local identity for one physical connection owner.
type ConnectionID string

var connectionIdentitySequence atomic.Uint64

type connectionIdentityState struct {
	once sync.Once
	id   ConnectionID
}

func (state *connectionIdentityState) ConnectionID() ConnectionID {
	if state == nil {
		return ""
	}
	state.once.Do(func() { state.id = NewConnectionID("connection") })
	return state.id
}

// NewConnectionID creates a non-empty stable identity without exposing pointer addresses.
func NewConnectionID(prefix string) ConnectionID {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		prefix = "connection"
	}
	return ConnectionID(fmt.Sprintf("%s-%d", prefix, connectionIdentitySequence.Add(1)))
}

type managedConnection struct {
	id         ConnectionID
	connection Connection
	leaseMu    sync.Mutex
	leaseCount int
	leasesDone chan struct{}
	// 挂载前的操作仍释放原句柄，记录对应通道供物理关闭等待。
	priorLeases  []<-chan struct{}
	physical     *physicalConnectionClose
	managerOwned atomic.Bool
}

// 物理关闭一旦开始，就由这个结果记录唯一的驱动及其终态。迟到交接的别名共享同一结果。
type physicalConnectionClose struct {
	driver Connection
	once   sync.Once
	err    error
}

func newManagedConnection(connection Connection) *managedConnection {
	if isNilDatabaseDependency(connection) {
		return &managedConnection{connection: connection}
	}
	return &managedConnection{id: connection.ConnectionID(), connection: connection}
}

func (connection *managedConnection) Close() error {
	return connection.closeContext(context.Background(), false)
}

// 包装器请求仅能行使仍归自己的关闭权；管理器调用时已经封闭所有已发布包装器。
func (connection *managedConnection) closeContext(ctx context.Context, standalone bool) error {
	if connection == nil || isNilDatabaseDependency(connection.connection) {
		return ErrDatabaseUnavailable
	}
	physical, err := connection.claimPhysicalClose(ctx, standalone)
	if err != nil || physical == nil {
		return err
	}
	physical.once.Do(func() {
		// Once 也会在 panic 或 Goexit 后完成，先给后续调用者留下真实的未确认状态。
		physical.err = ErrConnectionCloseAborted
		physical.err = physical.driver.Close()
	})
	return physical.err
}

// inheritLeases 承接同一物理连接的旧包装器刚被替换时仍在使用的租约。
// 来源通道只等待、从不关闭；历史快照发布后不会改写已有元素。
func (connection *managedConnection) inheritLeases(previous *managedConnection, requireOpen bool) bool {
	if previous == nil || previous == connection {
		return true
	}
	previous.leaseMu.Lock()
	started := previous.physical
	prior, active := previous.priorLeases, previous.leasesDone
	previous.leaseMu.Unlock()
	connection.leaseMu.Lock()
	defer connection.leaseMu.Unlock()
	if started != nil {
		// 独立所有者先于交接提交了物理关闭。不能撤销，也不能再从管理器发起第二次。
		if connection.physical == nil {
			connection.physical = started
		}
		return false
	}
	if connection.physical != nil {
		return !requireOpen && len(prior) == 0 && active == nil
	}
	connection.priorLeases = append(connection.priorLeases, prior...)
	if active != nil {
		connection.priorLeases = append(connection.priorLeases, active)
	}
	return true
}

// addLease 记录一次数据库操作租约；调用方必须配对 releaseLease。
func (connection *managedConnection) addLease() bool {
	connection.leaseMu.Lock()
	defer connection.leaseMu.Unlock()
	if connection.physical != nil {
		return false
	}
	if connection.leaseCount == 0 {
		connection.leasesDone = make(chan struct{})
	}
	connection.leaseCount++
	return true
}

// releaseLease 释放数据库操作租约，并通知等待关闭的调用方。
func (connection *managedConnection) releaseLease() {
	connection.leaseMu.Lock()
	if connection.leaseCount > 0 {
		connection.leaseCount--
	}
	if connection.leaseCount == 0 && connection.leasesDone != nil {
		close(connection.leasesDone)
		connection.leasesDone = nil
	}
	connection.leaseMu.Unlock()
}

func (connection *managedConnection) claimPhysicalClose(ctx context.Context, standalone bool) (*physicalConnectionClose, error) {
	for consumed := 0; ; {
		if standalone && connection.managerOwned.Load() {
			return nil, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		connection.leaseMu.Lock()
		prior, done := connection.priorLeases[consumed:], connection.leasesDone
		if len(prior) == 0 && done == nil {
			// 与租约继承互斥，最后一刻复核借出和移交，封闭物理关闭的准入。
			if standalone && connection.managerOwned.Load() {
				connection.leaseMu.Unlock()
				return nil, nil
			}
			if connection.physical == nil {
				connection.physical = &physicalConnectionClose{driver: connection.connection}
			}
			physical := connection.physical
			connection.leaseMu.Unlock()
			return physical, nil
		}
		consumed += len(prior)
		connection.leaseMu.Unlock()
		for _, released := range prior {
			select {
			case <-released:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if done != nil {
			select {
			case <-done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
}
