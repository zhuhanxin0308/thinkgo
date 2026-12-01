package db

import (
	"container/list"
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
	// 仅在本轮租约移交后才登记接收者；每个接收者只保存仍在途的来源。
	sharedLeases *inheritedLeaseGroup
	priorLeases  *list.List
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
func (connection *managedConnection) inheritLeases(previous *managedConnection, requireOpen bool) bool {
	if previous == nil || previous == connection {
		return true
	}
	started, pending := previous.leasesForHandoff()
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
		if requireOpen {
			return false
		}
		for _, group := range pending {
			if group.active() {
				return false
			}
		}
		return true
	}
	for _, group := range pending {
		group.subscribe(connection)
	}
	return true
}

// 每组由同一来源的连续在途操作共用，一次归还通知所有承接它的物理所有者。
type inheritedLeaseGroup struct {
	done   <-chan struct{}
	mu     sync.Mutex
	owners map[*managedConnection]*list.Element
}

func (group *inheritedLeaseGroup) active() bool {
	select {
	case <-group.done:
		return false
	default:
		return true
	}
}

func (connection *managedConnection) leasesForHandoff() (*physicalConnectionClose, []*inheritedLeaseGroup) {
	connection.leaseMu.Lock()
	defer connection.leaseMu.Unlock()
	if connection.physical != nil {
		return connection.physical, nil
	}
	var pending []*inheritedLeaseGroup
	if connection.priorLeases != nil {
		pending = make([]*inheritedLeaseGroup, 0, connection.priorLeases.Len()+1)
		for entry := connection.priorLeases.Front(); entry != nil; entry = entry.Next() {
			pending = append(pending, entry.Value.(*inheritedLeaseGroup))
		}
	}
	if connection.leasesDone != nil {
		if connection.sharedLeases == nil {
			connection.sharedLeases = &inheritedLeaseGroup{done: connection.leasesDone}
		}
		pending = append(pending, connection.sharedLeases)
	}
	return nil, pending
}

// 调用方已持有所有者锁。关闭通道后不再接受新订阅，多次交接同一组只需等待一次。
func (group *inheritedLeaseGroup) subscribe(owner *managedConnection) {
	group.mu.Lock()
	defer group.mu.Unlock()
	if !group.active() || group.owners[owner] != nil {
		return
	}
	if owner.priorLeases == nil {
		owner.priorLeases = list.New()
	}
	if group.owners == nil {
		group.owners = make(map[*managedConnection]*list.Element)
	}
	group.owners[owner] = owner.priorLeases.PushBack(group)
}

// 通道已经关闭。先取走订阅，再分别取得所有者锁，避免与并发交接形成反向锁序。
func (group *inheritedLeaseGroup) releaseOwners() {
	group.mu.Lock()
	owners := group.owners
	group.owners = nil
	group.mu.Unlock()
	for owner, entry := range owners {
		owner.leaseMu.Lock()
		owner.removePriorLease(entry)
		owner.leaseMu.Unlock()
	}
}

func (connection *managedConnection) removePriorLease(entry *list.Element) {
	if connection.priorLeases != nil {
		connection.priorLeases.Remove(entry)
		if connection.priorLeases.Len() == 0 {
			connection.priorLeases = nil
		}
	}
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
	var shared *inheritedLeaseGroup
	if connection.leaseCount > 0 {
		connection.leaseCount--
	}
	if connection.leaseCount == 0 && connection.leasesDone != nil {
		close(connection.leasesDone)
		connection.leasesDone = nil
		shared = connection.sharedLeases
		connection.sharedLeases = nil
	}
	connection.leaseMu.Unlock()
	if shared != nil {
		shared.releaseOwners()
	}
}

func (connection *managedConnection) claimPhysicalClose(ctx context.Context, standalone bool) (*physicalConnectionClose, error) {
	for {
		if standalone && connection.managerOwned.Load() {
			return nil, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		connection.leaseMu.Lock()
		var done <-chan struct{} = connection.leasesDone
		for done == nil && connection.priorLeases != nil {
			entry := connection.priorLeases.Front()
			group := entry.Value.(*inheritedLeaseGroup)
			if group.active() {
				done = group.done
			} else {
				// 归还通知也可能正在等待此锁，已完成的组可由关闭方先摘除。
				connection.removePriorLease(entry)
			}
		}
		if done == nil {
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
		connection.leaseMu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
