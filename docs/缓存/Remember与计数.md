# Remember 与计数

## Remember

```go
applicationCache := app.Cache()
value, err := applicationCache.Remember("user:1", 10*time.Minute, func() (interface{}, error) {
	return loadUser(ctx, 1)
})
```

`Remember` 先读取缓存；命中（包括命中 nil）时不调用回调。未命中时，在同一进程、同一缓存管理器状态、同一 store 和同一 key 范围内合并并发加载：只有一个调用执行回调，其它调用等待并复用结果。

回调成功后才写入缓存。回调返回错误或写入失败时不会返回伪造的缓存成功；没有回调返回 `ErrNilRememberCallback`。回调发生 panic 时，等待者会收到可识别错误，执行回调的调用会重新抛出原 panic；合并状态会被清理，不会永久阻塞后续调用。

每个成功调用取得独立快照，包括初次缓存命中、二次检查命中和并发合并加载。回调原对象、内部共享结果、交给驱动的存储副本和各调用方返回值隔离可变数据；快照保留当前来源的具体 Go 类型、typed nil 和同一结果内部可表示的共享引用。`time.Time` 沿用标准值语义，保留单调时钟和关联时区身份；调用方必须将 `*time.Location` 视为只读，不应通过时区指针重新赋值其内容。加载时保留回调返回类型，命中时保留驱动解码得到的类型，不额外还原 File、Redis 或 DB 已经序列化的自定义类型。循环图、部分重叠的切片视图、锁或资源对象、私有可变字段等无法安全复制的值会返回 `ErrInvalidCacheValue`；加载结果在写入缓存前完成这一校验，不会先写入再报告类型不支持。调用方应在调用结束前保持回调返回对象稳定。

并发合并只在单进程内生效，不等价于 Redis 或数据库分布式锁。跨进程防击穿需要显式使用[缓存锁](缓存锁.md)。

使用支持 fencing 的驱动时，普通 `Remember` 在执行回调之前为实际加载保留代际。若 `Forget`、`ClearPrefix` 或 `Flush` 发布了适用范围的失效水位，且该水位不低于加载来源代际，旧结果不能再成为可见值，调用会返回 `ErrCacheLockLost`。不会只因为低代际的失效较晚发布就拒绝更新。期间同键的更新若先提交了更新值，也可能让旧加载返回 `ErrCacheLockLost`。读取到不同失效水位的调用可以创建独立加载，不需要等待旧回调结束。同一代际内，仍沿用原有的合并及取消规则。首次快速读取命中时不申请写入代际。若首次未命中，只有负责执行回调的调用者先申请写入代际，再读取一次；第二次读取命中会直接返回，不重复加载，申请本身失败则直接返回错误。

## RememberWithLock

需要跨管理器或跨进程合并加载时，可以显式使用驱动锁：

```go
value, err := applicationCache.RememberWithLock("user:1", 10*time.Minute, 30*time.Second, func() (interface{}, error) {
	return loadUser(ctx, 1)
})
```

该 API 会在未命中后等待并获取 `Lock`，获得锁后再次检查缓存，再执行回调并写入结果。锁等待有界；无法及时获取返回 `ErrCacheLockBusy`，提交时锁已过期或被替换返回 `ErrCacheLockLost`。Memory、File、Redis 和 DB 都支持该能力；自定义驱动必须同时实现 `DistributedLocker`、`LockRenewer` 和 `LockGuardedUpdater`，在回调期间自动续租，并在后端同一原子操作内检查 owner 与提交结果，避免丢锁后覆盖新持有者的值。缺少任一能力时会在执行加载回调前返回 `ErrCacheLockUnsupported`；普通 `Lock` API 不受此要求影响。

`RememberWithLock` 及其上下文版本采用相同的独立快照和写入前校验规则；快照失败也会完成租约清理。

## 计数

```go
count, err := applicationCache.Inc("login:count", 1)
count, err = applicationCache.Dec("login:count", 1)
```

计数值必须能无损转换成 `int64`：整数类型、精确整数浮点和 JSON 整数可以使用；字符串、布尔、小数、NaN、无穷和超出范围的值会返回 `ErrInvalidCounterValue`。步长不能为负数，结果超出 `int64` 范围返回 `ErrCounterOverflow`。

各驱动会尽可能保留已有 TTL。Redis 使用原子 `INCRBY`/`DECRBY`；Memory 和 File 在驱动锁内完成读取、计算、写入；DB 使用缓存表级条件租约锁覆盖跨进程读改写，并在 upsert 时兼容数据库的影响行数差异。
