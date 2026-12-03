package db

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
)

// ConnectionResolver 在所属工厂回调期间解析命名连接。取消上下文仅撤销本次等待。
// 解析器可并发调用；回调退出后再次调用会得到 ErrConnectionResolverExpired。
type ConnectionResolver func(ctx context.Context, name string) (*DB, error)

type factoryOrigin struct {
	manager *Manager
	attempt *lazyConnectionAttempt
	expired chan struct{}
}

// 业务保存过期解析器时只保留这个槽位，无须继续持有管理器、已发布连接或上一轮构建。
type factoryResolver struct{ active atomic.Pointer[factoryOrigin] }

func (r *factoryResolver) resolve(ctx context.Context, name string) (*DB, error) {
	origin := r.active.Load()
	if origin == nil {
		return nil, ErrConnectionResolverExpired
	}
	if ctx == nil {
		return nil, ErrInvalidDatabaseContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return origin.manager.connection(ctx, name, origin)
}

func (m *Manager) callFactory(registered *lazyConnectionFactory, attempt *lazyConnectionAttempt) (*DB, error) {
	if registered.resolve == nil {
		return callConnectionFactorySafely(registered.build)
	}
	origin := &factoryOrigin{manager: m, attempt: attempt, expired: make(chan struct{})}
	var resolver factoryResolver
	resolver.active.Store(origin)
	return callConnectionFactorySafely(func() (*DB, error) {
		defer func() {
			m.lock.Lock()
			resolver.active.Store(nil)
			attempt.waiting = nil
			close(origin.expired)
			m.lock.Unlock()
		}()
		return registered.resolve(resolver.resolve)
	})
}

// 管理器锁保护所有在途边。加入 from→to 前，从 to 广度优先查找一条回到 from 的路径。
// 节点是本轮构建而非名称；每个在途节点最多访问一次，重试不会继承上一轮的边。
func (from *lazyConnectionAttempt) addDependency(to *lazyConnectionAttempt) error {
	if from == to {
		return fmt.Errorf("%w: %s -> %s", ErrConnectionDependencyCycle, from.name, from.name)
	}
	if from.waiting[to] == 0 && len(to.waiting) != 0 {
		previous := map[*lazyConnectionAttempt]*lazyConnectionAttempt{to: nil}
		queue := []*lazyConnectionAttempt{to}
		for len(queue) != 0 {
			node := queue[0]
			queue = queue[1:]
			for next := range node.waiting {
				if _, visited := previous[next]; visited {
					continue
				}
				previous[next] = node
				if next == from {
					path := []string{from.name}
					for step := from; step != nil; step = previous[step] {
						path = append(path, step.name)
					}
					slices.Reverse(path[1:])
					return fmt.Errorf("%w: %s", ErrConnectionDependencyCycle, strings.Join(path, " -> "))
				}
				queue = append(queue, next)
			}
		}
	}
	if from.waiting == nil {
		from.waiting = make(map[*lazyConnectionAttempt]int)
	}
	from.waiting[to]++
	return nil
}

func (origin *factoryOrigin) releaseDependency(target *lazyConnectionAttempt) {
	origin.manager.lock.Lock()
	defer origin.manager.lock.Unlock()
	waiting := origin.attempt.waiting
	if waiting[target] > 1 {
		waiting[target]--
	} else {
		delete(waiting, target)
	}
}
