// Package formatonly 标记只读取冻结格式的内置驱动。
package formatonly

import (
	"reflect"
	"sync"
)

var receiverTypes sync.Map

// Register 在内置驱动包初始化时登记确切接收者，不执行第三方实例上的方法。
func Register[T any]() { receiverTypes.Store(reflect.TypeFor[T](), struct{}{}) }

// Match 核对实际类型，第三方嵌入内置驱动后仍走独立数据副本路径。
func Match(driver any) bool {
	_, ok := receiverTypes.Load(reflect.TypeOf(driver))
	return ok
}
