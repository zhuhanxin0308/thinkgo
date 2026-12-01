package context

import (
	"reflect"
	"time"
)

var (
	jsonTimeType        = reflect.TypeOf(time.Time{})
	jsonTimePointerType = reflect.TypeOf((*time.Time)(nil))
	jsonTimeBytesType   = reflect.TypeFor[[]byte]()
	jsonTimeIsZeroType  = reflect.TypeFor[interface{ IsZero() bool }]()
)

type jsonTimeVisit struct {
	typ      reflect.Type
	pointer  uintptr
	length   int
	capacity int
}

type jsonTimeCopies struct {
	refs   map[jsonTimeVisit]reflect.Value
	fields map[jsonTimeVisit]reflect.Value
}

// NormalizeJSONTimes 将标准 time.Time 递归转换为 UTC，统一 HTTP JSON 时间协议。
func NormalizeJSONTimes(value interface{}) interface{} {
	source := reflect.ValueOf(value)
	project := source.IsValid() && mayProjectJSONTime(source.Type()) && requiresJSONTimeProjection(source, make(map[jsonTimeVisit]bool), false, false, nil)
	var copies jsonTimeCopies
	// 一旦需要投影，公开路径也要进入同一份快照；标准库可能整段接管其中的切片或映射。
	if project || containsJSONTime(source, make(map[jsonTimeVisit]struct{}), false) {
		copies.refs = make(map[jsonTimeVisit]reflect.Value)
		if project {
			copies.fields = make(map[jsonTimeVisit]reflect.Value)
		}
		normalized := normalizeJSONTimeValue(source, copies, false)
		value = normalized.Interface()
	}
	if project {
		return jsonTimeProjection{reflect.ValueOf(value), copies}
	}
	return value
}

// containsJSONTime 先用只读反射探测时间值，避免普通 JSON 结果被无条件深拷贝。
func containsJSONTime(value reflect.Value, visited map[jsonTimeVisit]struct{}, expanded bool) bool {
	if !value.IsValid() {
		return false
	}
	if value.Type() == jsonTimeType {
		return true
	}
	if value.Type() == jsonTimePointerType {
		return !value.IsNil()
	}
	if value.Type() == jsonTimeBytesType || !expanded && usesJSONTimeEncoder(value) {
		return false
	}

	switch value.Kind() {
	case reflect.Interface:
		return !value.IsNil() && containsJSONTime(value.Elem(), visited, false)
	case reflect.Pointer:
		if value.IsNil() {
			return false
		}
		visit := jsonTimeVisit{typ: value.Type(), pointer: value.Pointer()}
		if _, exists := visited[visit]; exists {
			return false
		}
		visited[visit] = struct{}{}
		return containsJSONTime(value.Elem(), visited, expanded)
	case reflect.Map:
		if value.IsNil() {
			return false
		}
		visit := jsonTimeVisit{typ: value.Type(), pointer: value.Pointer()}
		if _, exists := visited[visit]; exists {
			return false
		}
		visited[visit] = struct{}{}
		iter := value.MapRange()
		for iter.Next() {
			if containsJSONTime(iter.Value(), visited, false) {
				return true
			}
		}
	case reflect.Slice:
		if value.IsNil() {
			return false
		}
		visit := jsonTimeVisit{typ: value.Type(), pointer: value.Pointer(), length: value.Len(), capacity: value.Cap()}
		if _, exists := visited[visit]; exists {
			return false
		}
		visited[visit] = struct{}{}
		for index := 0; index < value.Len(); index++ {
			if containsJSONTime(value.Index(index), visited, false) {
				return true
			}
		}
	case reflect.Array:
		for index := 0; index < value.Len(); index++ {
			if containsJSONTime(value.Index(index), visited, false) {
				return true
			}
		}
	case reflect.Struct:
		return visitJSONTimeFields(value, reflect.Value{}, func(source, _ reflect.Value, expanded bool) bool {
			return containsJSONTime(source, visited, expanded)
		})
	}
	return false
}

func normalizeJSONTimeValue(value reflect.Value, copies jsonTimeCopies, expanded bool) reflect.Value {
	if !value.IsValid() {
		return value
	}
	if value.Type() == jsonTimeType {
		return reflect.ValueOf(value.Interface().(time.Time).UTC())
	}
	if value.Type() == jsonTimePointerType {
		if value.IsNil() {
			return value
		}
		utc := value.Interface().(*time.Time).UTC()
		return reflect.ValueOf(&utc)
	}
	if !expanded && usesJSONTimeEncoder(value) {
		return value
	}
	if !expanded && copies.fields != nil && jsonTimeKeepsStream(value) {
		// 无公开时间可转换、也无需快照省略状态的流式业务句柄，应由原接收者编码。
		return value
	}

	switch value.Kind() {
	case reflect.Interface:
		if value.IsNil() {
			return value
		}
		return normalizeJSONTimeValue(value.Elem(), copies, false)
	case reflect.Pointer:
		if value.IsNil() {
			return value
		}
		visit := jsonTimeVisit{typ: value.Type(), pointer: value.Pointer()}
		if cloned, exists := copies.refs[visit]; exists {
			return cloned
		}
		clone := reflect.New(value.Type().Elem())
		copies.refs[visit] = clone
		setNormalizedValue(clone.Elem(), normalizeJSONTimeValue(value.Elem(), copies, expanded), value.Elem())
		bindJSONTimeEncoderFields(value.Elem(), clone.Elem(), copies.fields)
		return clone
	case reflect.Map:
		if value.IsNil() {
			return value
		}
		visit := jsonTimeVisit{typ: value.Type(), pointer: value.Pointer()}
		if cloned, exists := copies.refs[visit]; exists {
			return cloned
		}
		clone := reflect.MakeMapWithSize(value.Type(), value.Len())
		copies.refs[visit] = clone
		for _, key := range value.MapKeys() {
			original := value.MapIndex(key)
			normalized := normalizeJSONTimeValue(original, copies, false)
			if !normalized.IsValid() || !normalized.Type().AssignableTo(value.Type().Elem()) {
				normalized = original
			}
			clone.SetMapIndex(key, normalized)
		}
		return clone
	case reflect.Slice:
		if value.IsNil() {
			return value
		}
		visit := jsonTimeVisit{typ: value.Type(), pointer: value.Pointer(), length: value.Len(), capacity: value.Cap()}
		if cloned, exists := copies.refs[visit]; exists {
			return cloned
		}
		length, capacity := value.Len(), value.Len()
		if length < value.Cap() && reflect.PointerTo(value.Type()).Implements(jsonTimeIsZeroType) {
			// 具名切片的 IsZero 可以合法读到底层容量，保留这些元素供业务判定。
			capacity = value.Cap()
		}
		clone := reflect.MakeSlice(value.Type(), length, capacity)
		if capacity > length {
			reflect.Copy(clone.Slice(length, capacity), value.Slice(length, capacity))
		}
		copies.refs[visit] = clone
		if value.Type() == jsonTimeBytesType {
			reflect.Copy(clone, value)
			return clone
		}
		for index := 0; index < value.Len(); index++ {
			setNormalizedValue(clone.Index(index), normalizeJSONTimeValue(value.Index(index), copies, false), value.Index(index))
			bindJSONTimeEncoderFields(value.Index(index), clone.Index(index), copies.fields)
		}
		return clone
	case reflect.Array:
		clone := reflect.New(value.Type()).Elem()
		for index := 0; index < value.Len(); index++ {
			setNormalizedValue(clone.Index(index), normalizeJSONTimeValue(value.Index(index), copies, false), value.Index(index))
		}
		return clone
	case reflect.Struct:
		clone := reflect.New(value.Type()).Elem()
		clone.Set(value)
		visitJSONTimeFields(value, clone, func(source, target reflect.Value, expanded bool) bool {
			setNormalizedValue(target, normalizeJSONTimeValue(source, copies, expanded), source)
			return false
		})
		return clone
	default:
		return value
	}
}

// usesJSONTimeEncoder 按原始值的位置判断编码器；映射和接口中的按值元素不可寻址。
func usesJSONTimeEncoder(value reflect.Value) bool {
	if value.Kind() == reflect.Interface {
		return false
	}
	typ := jsonTimeEncoderType(value)
	if typ.NumMethod() == 0 {
		return false
	}
	for _, encoder := range jsonTimeEncoderTypes {
		if typ.Implements(encoder) {
			return true
		}
	}
	return false
}

func jsonTimeEncoderType(value reflect.Value) reflect.Type {
	t := value.Type()
	if value.CanAddr() && t.Kind() != reflect.Pointer {
		return reflect.PointerTo(t)
	}
	return t
}

func jsonTimeHasIsZero(t reflect.Type) bool {
	return t.Implements(jsonTimeIsZeroType) || reflect.PointerTo(t).Implements(jsonTimeIsZeroType)
}

// visitJSONTimeFields 在两阶段使用同一组字段；探测时没有目标，找到时间后即可返回。
func visitJSONTimeFields(source, target reflect.Value, visit func(source, target reflect.Value, expanded bool) bool) bool {
	for i := 0; i < source.NumField(); i++ {
		field := source.Type().Field(i)
		value := source.Field(i)
		var dst reflect.Value
		if target.IsValid() {
			dst = target.Field(i)
		}
		if field.IsExported() {
			if visit(value, dst, expandsJSONTimeField(field)) {
				return true
			}
			continue
		}
		// 私有匿名值结构已随外层整体复制，可直接访问其导出后代。私有指针则仍指向原对象。
		if !field.Anonymous || field.Type.Kind() != reflect.Struct {
			continue
		}
		if field.Tag.Get("json") == "-" || !expandsJSONTimeField(field) && usesJSONTimeEncoder(value) {
			continue
		}
		if visitJSONTimeFields(value, dst, visit) {
			return true
		}
	}
	return false
}

// setNormalizedValue 将递归结果安全写回原始容器，保留无法转换的原值。
func setNormalizedValue(target, normalized, fallback reflect.Value) {
	if !target.CanSet() {
		return
	}
	if normalized.IsValid() && normalized.Type().AssignableTo(target.Type()) {
		target.Set(normalized)
		return
	}
	if fallback.IsValid() && fallback.Type().AssignableTo(target.Type()) {
		target.Set(fallback)
		return
	}
	target.Set(reflect.Zero(target.Type()))
}
