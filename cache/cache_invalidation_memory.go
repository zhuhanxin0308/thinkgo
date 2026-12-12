package cache

import (
	"context"
	"errors"
)

// 内存驱动独占进程内的存储，只在这里记录原键，以便回收前核实物理值。
// 文件和共享后端没有本机之外的读写证明，继续使用原有十进制水位。
type memoryKeyFence struct {
	Key        string
	Generation uint64
}

type memoryOperations interface {
	cacheEpochOperator
	ActiveCacheOperations() int64
}

func memoryWindow(ctx context.Context, d Driver) memoryOperations {
	if _, locked := ctx.Value(tagMutationLeaseKey{}).(tagMutationLease); !locked {
		return nil
	}
	for {
		ns, ok := d.(*NamespaceDriver)
		if !ok {
			break
		}
		d = ns.driver
	}
	window, _ := d.(memoryOperations)
	return window
}

// 只有当前清理操作还在执行时，此前观察过旧水位的读写才已经全部退出。
// 保留未完成、无证明或仍有底层值的水位。在原子更新中再核对代际，防止删除较新的证据。
func retirementCandidates(d Driver, window memoryOperations, raw any) (map[string]memoryKeyFence, error) {
	values, _ := raw.(map[string]any)
	if window == nil || len(values) < maxCacheInvalidationScopes || window.ActiveCacheOperations() != 1 {
		return nil, nil
	}
	retired := make(map[string]memoryKeyFence, len(values))
	for scope, entry := range values {
		fence, ok := entry.(memoryKeyFence)
		if !ok || keyInvalidationScope(fence.Key) != scope {
			continue
		}
		found, err := d.Has(fence.Key)
		if err != nil {
			return nil, err
		}
		if !found {
			retired[scope] = fence
		}
	}
	return retired, nil
}

// 单键仍优先一次原子提交，达到回收阈值后才在驱动锁外查验物理值。
var errCheckMemoryFences = errors.New("需要核验可回收的内存失效水位")

// 无法证明可回收的水位仍遵守原来的数量上限。进程内临时峰值受相同的桶字节预算约束。
func validScopeCount(values map[string]any) bool {
	if len(values) <= maxCacheInvalidationScopes {
		return true
	}
	permanent := 0
	for _, v := range values {
		if _, ok := v.(memoryKeyFence); !ok {
			permanent++
		}
	}
	return permanent < maxCacheInvalidationScopes
}
