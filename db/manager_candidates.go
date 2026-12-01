package db

import (
	"errors"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/cleanup"
)

// DiscardUnregistered 回收装配失败且尚未发布的候选包装器。调用者应交还同一批次的全部剩余候选，
// 以便按物理身份合并关闭。已由管理器托管的包装器和物理连接继续服务。
func (m *Manager) DiscardUnregistered(candidates ...*DB) (result error) {
	if m == nil {
		return ErrDatabaseUnavailable
	}
	handles, tracked, result := m.reserveDiscardedConnections(candidates)
	if len(handles) == 0 {
		return result
	}
	if tracked {
		defer m.factoryWG.Done()
	}
	defer func() {
		m.lock.Lock()
		defer m.lock.Unlock()
		for _, handle := range handles {
			if m.discarding[handle.id] == handle {
				delete(m.discarding, handle.id)
			}
		}
		// 工厂异常退出时无法把清理错误交给首次调用者，仍需在管理器关闭时聚合。
		if result != nil {
			m.pendingCloseErr = errors.Join(m.pendingCloseErr, result)
		}
	}()
	closeManagedConnections(handles, &result)
	return result
}

// 先在与 Add 相同的锁下核对所有权并封闭包装器，驱动关闭及租约等待均在锁外执行。
func (m *Manager) reserveDiscardedConnections(candidates []*DB) ([]*managedConnection, bool, error) {
	m.lock.Lock()
	defer m.lock.Unlock()
	var handles []*managedConnection
	var admissionErr error
	seen := make(map[*managedConnection]bool)
	for _, candidate := range candidates {
		if candidate == nil {
			continue
		}
		candidate.mu.Lock()
		handle := candidate.connection
		if handle == nil || handle.managerOwned.Load() {
			candidate.mu.Unlock()
			continue
		}
		candidate.closed = true
		// 候选的物理关闭权在同一锁内交还；保留过该包装器的调用方不能重新关闭旧句柄。
		handle.leaseMu.Lock()
		handle.managerOwned.Store(true)
		handle.leaseMu.Unlock()
		candidate.connection = nil
		candidate.mu.Unlock()
		if owner := m.handles[handle.id]; owner != nil {
			if !owner.inheritLeases(handle, false) {
				admissionErr = ErrDatabaseClosed
			}
			continue
		}
		if handle.id != "" {
			if owner := m.discarding[handle.id]; owner != nil {
				if !owner.inheritLeases(handle, false) {
					admissionErr = ErrDatabaseClosed
				}
				handle = owner
			} else {
				if m.discarding == nil {
					m.discarding = make(map[ConnectionID]*managedConnection)
				}
				m.discarding[handle.id] = handle
			}
		}
		if !seen[handle] {
			seen[handle] = true
			handles = append(handles, handle)
		}
	}
	tracked := len(handles) != 0 && !m.closed
	if tracked {
		// 与工厂共用准入及排空屏障，关闭期间已经在运行的工厂由其原租约负责。
		m.factoryWG.Add(1)
	}
	return handles, tracked, admissionErr
}

// 每个句柄有独立的收尾边界；驱动异常退出时保存它已发布的失败，再继续原协程退出。
func closeManagedConnections(handles []*managedConnection, result *error) {
	for _, handle := range handles {
		defer func() {
			err := cleanup.Call(handle.Close, func(bool) {
				*result = errors.Join(*result, ErrConnectionCloseAborted)
			})
			*result = errors.Join(*result, err)
		}()
	}
}
