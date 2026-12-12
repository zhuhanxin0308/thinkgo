// Package snapshot 隔离可安全复制的 Go 值，并保留原类型和可表示的共享引用。
package snapshot

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"time"
)

// MaxDepth 限制递归快照的嵌套深度。
const MaxDepth = 64

// MaxNodes 限制单次配置快照展开的总节点预算，防止共享容器指数级膨胀。
const MaxNodes = 65536

// ErrUnsupportedValue 表示源值无法安全复制。
var ErrUnsupportedValue = errors.New("数据无法安全复制")

// ErrNodeLimit 表示剩余节点预算无法容纳本次复制，仍可按 ErrUnsupportedValue 分类。
var ErrNodeLimit = fmt.Errorf("%w: 快照节点数超过上限", ErrUnsupportedValue)

// CheckBudget 只判断直接成员的最小节点需求，不预扣预算；nil 表示调用方未设预算。
func CheckBudget(remaining *int, required int) error {
	if remaining != nil && *remaining < required {
		return ErrNodeLimit
	}
	return nil
}

func consumeNode(remaining *int) error {
	if remaining == nil {
		return nil
	}
	if err := CheckBudget(remaining, 1); err != nil {
		return err
	}
	*remaining--
	return nil
}

type visitKey struct {
	typ      reflect.Type
	pointer  uintptr
	length   int
	capacity int
}

type copiedReference struct {
	value  reflect.Value
	height int
}

type span struct {
	start, end uintptr
}

// Spans 跟踪可访问的存储范围，用于跨独立快照分支校验内部别名。
type Spans struct {
	ranges []span
	seen   map[visitKey]struct{}
}

type valueCopier struct {
	visited   map[visitKey]copiedReference
	spans     *Spans
	remaining *int
}

// Copy 完整验证并复制单个 Go 值。
func Copy(input interface{}) (interface{}, error) {
	var spans Spans
	value, err := CopyAt(input, 0, &spans)
	if err != nil {
		return nil, err
	}
	err = spans.Validate()
	runtime.KeepAlive(input)
	if err != nil {
		return nil, err
	}
	return value, nil
}

// CopyAt 从指定深度复制分支，调用方负责在所有分支完成后校验共用的 Spans。
func CopyAt(input interface{}, depth int, spans *Spans) (interface{}, error) {
	return CopyAtWithBudget(input, depth, spans, nil)
}

// CopyAtWithBudget 从指定深度和剩余节点预算复制分支。
func CopyAtWithBudget(input interface{}, depth int, spans *Spans, remaining *int) (interface{}, error) {
	if input == nil {
		return nil, consumeNode(remaining)
	}
	value := reflect.ValueOf(input)
	copier := valueCopier{spans: spans, remaining: remaining}
	deepest := depth
	copied, err := copier.copyValue(value, depth, &deepest)
	if err != nil {
		return nil, err
	}
	return copied.Interface(), nil
}

func (copier *valueCopier) copyValue(value reflect.Value, depth int, deepest *int) (reflect.Value, error) {
	if err := consumeNode(copier.remaining); err != nil {
		return reflect.Value{}, err
	}
	if depth > MaxDepth {
		return reflect.Value{}, fmt.Errorf("%w: 值嵌套过深", ErrUnsupportedValue)
	}
	*deepest = max(*deepest, depth)
	typ := value.Type()
	if valueHasIdentity(value) {
		return reflect.Value{}, fmt.Errorf("%w: %s 含有锁或资源状态", ErrUnsupportedValue, typ)
	}
	switch value.Kind() {
	case reflect.Interface:
		if value.IsNil() {
			return value, nil
		}
		copied, err := copier.copyValue(value.Elem(), depth+1, deepest)
		if err != nil {
			return reflect.Value{}, err
		}
		result := reflect.New(typ).Elem()
		result.Set(copied)
		return result, nil
	case reflect.Pointer, reflect.Map, reflect.Slice:
		return copier.copyReference(value, depth, deepest)
	case reflect.Array:
		if err := CheckBudget(copier.remaining, value.Len()); err != nil {
			return reflect.Value{}, err
		}
		result := reflect.New(typ).Elem()
		return copier.copyElements(result, value, depth, deepest)
	case reflect.Struct:
		return copier.copyStruct(value, depth, deepest)
	case reflect.Chan, reflect.Func, reflect.UnsafePointer:
		return reflect.Value{}, fmt.Errorf("%w: %s", ErrUnsupportedValue, typ)
	default:
		return value, nil
	}
}

func (copier *valueCopier) copyReference(value reflect.Value, depth int, deepest *int) (reflect.Value, error) {
	if value.IsNil() {
		return value, nil
	}
	typ := value.Type()
	visit := visitKey{typ: typ, pointer: value.Pointer()}
	if value.Kind() == reflect.Map {
		// 不同的可转换映射类型可以共享同一存储。以空类型标记映射身份，与指针及切片区分。
		visit.typ = nil
	}
	if value.Kind() == reflect.Slice {
		visit.length, visit.capacity = value.Len(), value.Cap()
	}
	if copied, exists := copier.visited[visit]; exists {
		if !copied.value.IsValid() {
			return reflect.Value{}, fmt.Errorf("%w: %s 含有循环引用", ErrUnsupportedValue, typ)
		}
		if depth+copied.height > MaxDepth {
			return reflect.Value{}, fmt.Errorf("%w: 值嵌套过深", ErrUnsupportedValue)
		}
		*deepest = max(*deepest, depth+copied.height)
		if copied.value.Type() != typ {
			if !copied.value.CanConvert(typ) {
				return reflect.Value{}, fmt.Errorf("%w: 共享映射无法转换为 %s", ErrUnsupportedValue, typ)
			}
			return copied.value.Convert(typ), nil
		}
		return copied.value, nil
	}
	if value.Kind() != reflect.Pointer {
		// 只有首次展开的映射和切片需要为每个直接成员至少访问一个节点。
		if err := CheckBudget(copier.remaining, value.Len()); err != nil {
			return reflect.Value{}, err
		}
	}
	// 尚未完成的节点只作为循环检测标记。完成后复用副本，保留已共享的引用。
	if copier.visited == nil {
		copier.visited = make(map[visitKey]copiedReference)
	}
	copier.visited[visit] = copiedReference{}
	copier.spans.Record(value)
	branchDepth := depth
	var result reflect.Value
	switch value.Kind() {
	case reflect.Pointer:
		elem, err := copier.copyValue(value.Elem(), depth+1, &branchDepth)
		if err != nil {
			return reflect.Value{}, err
		}
		result = reflect.New(typ.Elem()).Convert(typ)
		result.Elem().Set(elem)
	case reflect.Map:
		result = reflect.MakeMapWithSize(typ, value.Len())
		entries := value.MapRange()
		for entries.Next() {
			key := entries.Key()
			// 每项的基础节点由值承担，复合键展开的后代仍与值共用预算。
			if err := copier.checkImmutable(key, depth+1, &branchDepth); err != nil {
				return reflect.Value{}, fmt.Errorf("%s 的键: %w", typ, err)
			}
			item, err := copier.copyValue(entries.Value(), depth+1, &branchDepth)
			if err != nil {
				return reflect.Value{}, err
			}
			result.SetMapIndex(key, item)
		}
	case reflect.Slice:
		var err error
		result, err = copier.copyElements(reflect.MakeSlice(typ, value.Len(), value.Len()), value, depth, &branchDepth)
		if err != nil {
			return reflect.Value{}, err
		}
	}
	copier.visited[visit] = copiedReference{value: result, height: branchDepth - depth}
	*deepest = max(*deepest, branchDepth)
	return result, nil
}

func (copier *valueCopier) copyElements(result, value reflect.Value, depth int, deepest *int) (reflect.Value, error) {
	// 首次展开的容器已预检直接成员预算。仅内建 byte 不可能拥有资源身份；
	// 最大深度处走普通路径，保留空切片及首个子节点失败时的计费语义。
	if value.Kind() == reflect.Slice && value.Type().Elem() == reflect.TypeFor[byte]() && value.Len() > 0 && depth < MaxDepth {
		if copier.remaining != nil {
			*copier.remaining -= value.Len()
		}
		*deepest = max(*deepest, depth+1)
		reflect.Copy(result, value)
		return result, nil
	}
	for index := range value.Len() {
		item, err := copier.copyValue(value.Index(index), depth+1, deepest)
		if err != nil {
			return reflect.Value{}, err
		}
		result.Index(index).Set(item)
	}
	return result, nil
}

func (copier *valueCopier) copyStruct(value reflect.Value, depth int, deepest *int) (reflect.Value, error) {
	typ := value.Type()
	if typ == reflect.TypeFor[time.Time]() {
		return value, nil
	}
	result := reflect.New(typ).Elem()
	hasPrivateFields := false
	for index := range value.NumField() {
		field := value.Field(index)
		if !typ.Field(index).IsExported() {
			if err := copier.checkImmutableChild(field, depth+1, deepest); err != nil {
				return reflect.Value{}, fmt.Errorf("%s.%s: %w", typ, typ.Field(index).Name, err)
			}
			hasPrivateFields = true
			continue
		}
		copied, err := copier.copyValue(field, depth+1, deepest)
		if err != nil {
			return reflect.Value{}, err
		}
		result.Field(index).Set(copied)
	}
	if !hasPrivateFields {
		return result, nil
	}
	// 所有字段验证完成后保留安全的私有字段，再以已隔离的公开字段覆盖原引用。
	withPrivate := reflect.New(typ).Elem()
	withPrivate.Set(value)
	for index := range value.NumField() {
		if typ.Field(index).IsExported() {
			withPrivate.Field(index).Set(result.Field(index))
		}
	}
	return withPrivate, nil
}

func (copier *valueCopier) checkImmutableChild(value reflect.Value, depth int, deepest *int) error {
	if err := consumeNode(copier.remaining); err != nil {
		return err
	}
	return copier.checkImmutable(value, depth, deepest)
}

func (copier *valueCopier) checkImmutable(value reflect.Value, depth int, deepest *int) error {
	if depth > MaxDepth {
		return fmt.Errorf("%w: 值嵌套过深", ErrUnsupportedValue)
	}
	*deepest = max(*deepest, depth)
	if valueHasIdentity(value) {
		return fmt.Errorf("%w: %s 含有锁或资源状态", ErrUnsupportedValue, value.Type())
	}
	switch value.Kind() {
	case reflect.Bool, reflect.String,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		return nil
	case reflect.Interface:
		if !value.IsNil() {
			return copier.checkImmutableChild(value.Elem(), depth+1, deepest)
		}
	case reflect.Struct:
		if value.Type() == reflect.TypeFor[time.Time]() {
			return nil
		}
		for index := range value.NumField() {
			if err := copier.checkImmutableChild(value.Field(index), depth+1, deepest); err != nil {
				return err
			}
		}
	case reflect.Array:
		if err := CheckBudget(copier.remaining, value.Len()); err != nil {
			return err
		}
		for index := range value.Len() {
			if err := copier.checkImmutableChild(value.Index(index), depth+1, deepest); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("%w: %s 含有可变引用", ErrUnsupportedValue, value.Type())
	}
	return nil
}

func valueHasIdentity(value reflect.Value) bool {
	typ := value.Type()
	// 非命名基础类型不能声明方法；匿名结构体仍可能通过嵌入字段取得资源方法。
	if typ.PkgPath() == "" && typ.Kind() != reflect.Struct {
		return false
	}
	// 保留公开 typed nil 的空值语义；指针与接口仍沿原路径递归检查实际内容。
	if (value.Kind() == reflect.Map || value.Kind() == reflect.Slice) && value.IsNil() {
		return false
	}
	pointer := reflect.PointerTo(typ)
	// *T 的方法集包含 T 的方法；命名标量、数组和容器也可能代表外部资源。
	return pointer.Implements(reflect.TypeFor[sync.Locker]()) || pointer.Implements(reflect.TypeFor[io.Closer]())
}

// Record 记录可访问的指针和切片存储范围；完全相同的切片视图或指针身份只登记一次。
func (spans *Spans) Record(value reflect.Value) {
	if spans == nil {
		return
	}
	var size uintptr
	visit := visitKey{typ: value.Type()}
	switch value.Kind() {
	case reflect.Pointer:
		visit.pointer = value.Pointer()
		size = value.Type().Elem().Size()
	case reflect.Slice:
		visit.pointer = value.Pointer()
		visit.length, visit.capacity = value.Len(), value.Cap()
		size = uintptr(value.Cap()) * value.Type().Elem().Size()
	}
	if size == 0 {
		return
	}
	if spans.seen == nil {
		spans.seen = make(map[visitKey]struct{})
	}
	if _, exists := spans.seen[visit]; exists {
		return
	}
	spans.seen[visit] = struct{}{}
	start := visit.pointer
	spans.ranges = append(spans.ranges, span{start: start, end: start + size})
}

// Validate 拒绝无法通过独立复制保留的重叠存储范围。
func (spans *Spans) Validate() error {
	if spans == nil || len(spans.ranges) == 0 {
		return nil
	}
	slices.SortFunc(spans.ranges, func(left, right span) int {
		return cmp.Or(cmp.Compare(left.start, right.start), cmp.Compare(left.end, right.end))
	})
	var end uintptr
	for _, current := range spans.ranges {
		if current.start < end {
			return fmt.Errorf("%w: 指针或切片视图含有重叠存储", ErrUnsupportedValue)
		}
		end = current.end
	}
	return nil
}
