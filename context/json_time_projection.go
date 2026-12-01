package context

import (
	"bytes"
	"encoding/json"
	"maps"
	"reflect"
	"sync"
	"time"
)

// 私有匿名指针不能在副本里重新赋值。只有沿该指针确实读到标准时间才建立编码视图。
type jsonTimeProjection struct {
	value  reflect.Value
	copies jsonTimeCopies
}

type jsonTimeEncoding struct {
	path           map[jsonTimeVisit]bool
	copies         jsonTimeCopies
	omitEmptyGoVal bool
}

type jsonTimeFieldView struct {
	value   reflect.Value
	state   *jsonTimeEncoding
	private bool
}

func (p jsonTimeProjection) root(omitEmptyGoVal bool) jsonTimeFieldView {
	copies := jsonTimeCopies{refs: maps.Clone(p.copies.refs), fields: maps.Clone(p.copies.fields)}
	if copies.refs == nil {
		copies = jsonTimeCopies{
			refs: make(map[jsonTimeVisit]reflect.Value), fields: make(map[jsonTimeVisit]reflect.Value), onlyTimes: true,
		}
	}
	state := &jsonTimeEncoding{path: make(map[jsonTimeVisit]bool), copies: copies, omitEmptyGoVal: omitEmptyGoVal}
	return jsonTimeFieldView{p.value, state, false}
}

func (view jsonTimeFieldView) child(v reflect.Value, crosses bool) jsonTimeFieldView {
	if len(view.state.copies.fields) != 0 && v.CanAddr() {
		if original, found := view.state.copies.fields[jsonTimeFieldAddress(v)]; found {
			v = original.Elem()
		}
	}
	return jsonTimeFieldView{v, view.state, view.private || crosses}
}

type jsonTimeOmitView struct {
	jsonTimeFieldView
	empty bool
}

var jsonTimePotential sync.Map

// 不含私有匿名指针或动态接口的类型继续走原有单次探测，不增加元素遍历。
func mayProjectJSONTime(t reflect.Type) bool {
	if x, ok := jsonTimePotential.Load(t); ok {
		return x.(bool)
	}
	result := jsonTimePotentialType(t, make(map[reflect.Type]bool))
	jsonTimePotential.Store(t, result)
	return result
}

func jsonTimePotentialType(t reflect.Type, seen map[reflect.Type]bool) bool {
	if seen[t] || t == jsonTimeType {
		return false
	}
	seen[t] = true
	if jsonTimeCanStream(t) || jsonTimePointerEncoder(t) {
		return true
	}
	switch t.Kind() {
	case reflect.Interface:
		return true
	case reflect.Slice, reflect.Array, reflect.Pointer, reflect.Map:
		return jsonTimePotentialType(t.Elem(), seen)
	case reflect.Struct:
		for i := range t.NumField() {
			f := t.Field(i)
			if jsonTimeVisible(f) && f.Tag.Get("json") != "-" &&
				(!f.IsExported() && f.Type.Kind() == reflect.Pointer || jsonTimePotentialType(f.Type, seen)) {
				return true
			}
		}
	}
	return false
}

func jsonTimeReference(v reflect.Value) (key jsonTimeVisit, ok bool) {
	switch v.Kind() {
	case reflect.Slice:
		key.length, key.capacity = v.Len(), v.Cap()
	case reflect.Map, reflect.Pointer:
	default:
		return key, false
	}
	if v.IsNil() {
		return key, false
	}
	key.typ, key.pointer = v.Type(), v.Pointer()
	return key, true
}

func jsonTimeFieldAddress(v reflect.Value) jsonTimeVisit {
	return jsonTimeVisit{typ: v.Type(), pointer: v.Addr().Pointer()}
}

func jsonTimePointerEncoder(t reflect.Type) bool {
	ptr := reflect.PointerTo(t)
	if ptr.NumMethod() == 0 {
		return false
	}
	for _, method := range jsonTimeEncoderTypes {
		if ptr.Implements(method) && !t.Implements(method) {
			return true
		}
	}
	return false
}

// 指针和切片为按值字段提供最终存储。只在副本就位后记录原始字段地址，
// 标准库调用指针编码器时交还它的实际接收者，其余数据继续使用原快照。
func bindJSONTimeEncoderFields(source, target reflect.Value, fields map[jsonTimeVisit]reflect.Value) {
	if fields == nil || !source.CanAddr() || !target.CanAddr() || !mayProjectJSONTime(source.Type()) {
		return
	}
	t := source.Type()
	if source.CanInterface() && t.Kind() != reflect.Pointer && (jsonTimePointerEncoder(t) ||
		jsonTimeKeepsStream(source) && !jsonTimeStreamsValue(reflect.Zero(t))) {
		fields[jsonTimeFieldAddress(target)] = source.Addr()
		return
	}
	switch source.Kind() {
	case reflect.Struct:
		for i := range source.NumField() {
			field := t.Field(i)
			if jsonTimeVisible(field) && field.Tag.Get("json") != "-" {
				bindJSONTimeEncoderFields(source.Field(i), target.Field(i), fields)
			}
		}
	case reflect.Array:
		for i := range source.Len() {
			bindJSONTimeEncoderFields(source.Index(i), target.Index(i), fields)
		}
	}
}

func requiresJSONTimeProjection(v reflect.Value, seen map[jsonTimeVisit]bool, private, expanded bool, fields map[jsonTimeVisit]reflect.Value) bool {
	if !v.IsValid() {
		return false
	}
	if v.Type() == jsonTimeType || v.Type() == jsonTimePointerType {
		if !private || expanded || !v.CanInterface() {
			return false
		}
		if v.Kind() == reflect.Pointer {
			if v.IsNil() {
				return false
			}
			v = v.Elem()
		}
		_, offset := v.Interface().(time.Time).Zone()
		return offset != 0
	}
	if len(fields) != 0 && v.CanAddr() {
		if _, bound := fields[jsonTimeFieldAddress(v)]; bound {
			return true
		}
	}
	if !private && !mayProjectJSONTime(v.Type()) || v.Type() == jsonTimeBytesType || !expanded && usesJSONTimeEncoder(v) {
		return false
	}
	if key, ok := jsonTimeReference(v); ok {
		if wasPrivate, found := seen[key]; found && (wasPrivate || !private) {
			return false
		}
		seen[key] = private
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		return !v.IsNil() && requiresJSONTimeProjection(v.Elem(), seen, private, expanded, fields)
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			if requiresJSONTimeProjection(v.Index(i), seen, private, false, fields) {
				return true
			}
		}
	case reflect.Map:
		it := v.MapRange()
		for it.Next() {
			if requiresJSONTimeProjection(it.Value(), seen, private, false, fields) {
				return true
			}
		}
	case reflect.Struct:
		for _, field := range jsonTimeSchemaFor(v.Type()).members {
			member, err := v.FieldByIndexErr(field.index)
			if err == nil && requiresJSONTimeProjection(member, seen, private || field.private, field.mapIn, fields) {
				return true
			}
		}
	}
	return false
}

func jsonTimeVisible(f reflect.StructField) bool {
	t := f.Type
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return f.IsExported() || f.Anonymous && t.Kind() == reflect.Struct
}

func (v jsonTimeProjection) MarshalJSON() ([]byte, error) {
	return v.root(true).MarshalJSON()
}

func (v jsonTimeFieldView) MarshalJSON() ([]byte, error) {
	var data bytes.Buffer
	e := json.NewEncoder(&data)
	e.SetEscapeHTML(false)
	err := v.encode(e.Encode, false, nil)
	return bytes.TrimSuffix(data.Bytes(), []byte{'\n'}), err
}

// 标准库在该字段的实际位置、轮到编码时才调用 IsZero，包括其用户定义的方法。
func (view *jsonTimeOmitView) IsZero() bool {
	v := view.value
	if (v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface) && v.IsNil() {
		return true
	}
	t := jsonTimeIsZeroType
	if v.Type().Implements(t) && v.CanInterface() {
		if v.Kind() == reflect.Interface && v.Elem().Kind() == reflect.Pointer && v.Elem().IsNil() {
			return true
		}
		return v.Interface().(interface{ IsZero() bool }).IsZero() || view.empty
	}
	if reflect.PointerTo(v.Type()).Implements(t) && v.CanInterface() {
		if !v.CanAddr() {
			copy := reflect.New(v.Type()).Elem()
			copy.Set(v)
			v = copy
		}
		return v.Addr().Interface().(interface{ IsZero() bool }).IsZero() || view.empty
	}
	return v.IsZero() || view.empty
}

func (view jsonTimeFieldView) encode(write func(any) error, fallback bool, streamChild func(jsonTimeFieldView) error) error {
	v := view.value
	if !v.IsValid() {
		return write(nil)
	}
	if key, ok := jsonTimeReference(v); ok {
		if view.state.path[key] {
			return &json.UnsupportedValueError{Value: v, Str: "encountered a cycle via " + v.Type().String()}
		}
		view.state.path[key] = true
		defer delete(view.state.path, key)
	}
	if !fallback && v.CanInterface() && (!mayProjectJSONTime(v.Type()) || !requiresJSONTimeProjection(v, make(map[jsonTimeVisit]bool), view.private, false, view.state.copies.fields)) {
		return write(view.native())
	}
	if !v.CanInterface() && usesJSONTimeEncoder(v) && !(v.Kind() == reflect.Pointer && v.IsNil()) {
		// 旧标准库无法调用具名私有字段的方法。保留编码失败，避免展开其内部表示。
		return &json.UnsupportedTypeError{Type: v.Type()}
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return write(nil)
		}
		child := view.child(v.Elem(), false)
		if streamChild != nil {
			// 外层指针没有方法时，内层仍可能通过自己的流式方法接管同一编码位置。
			return streamChild(child)
		}
		return child.encode(write, fallback, nil)
	case reflect.Map:
		return write(view.projectMap().Interface())
	case reflect.Slice, reflect.Array:
		list := make([]jsonTimeFieldView, v.Len())
		for i := range list {
			list[i] = view.child(v.Index(i), false)
		}
		return write(list)
	case reflect.Struct:
		schema := jsonTimeSchemaFor(v.Type())
		if schema.err != nil {
			return schema.err
		}
		dst := reflect.New(schema.typ).Elem()
		schema.fill(dst, view)
		if v.CanAddr() {
			return write(dst.Addr().Interface())
		}
		return write(dst.Interface())
	}
	return write(nil)
}

func (view jsonTimeFieldView) normalized() reflect.Value {
	if view.private {
		return normalizeJSONTimeValue(view.value, view.state.copies, false)
	}
	return view.value
}

// 私有提升字段和公开接口可能引用同一对象。IsZero 和后续编码必须看到同一接收者。
func (view jsonTimeFieldView) sharedOmissionReceiver() jsonTimeFieldView {
	v := view.value
	if !view.private || !v.CanInterface() {
		return view
	}
	receiver := v
	if v.Kind() == reflect.Interface {
		receiver = v.Elem()
	}
	if !receiver.IsValid() || !jsonTimeHasIsZero(receiver.Type()) {
		return view
	}
	// 不透明业务编码器在公开路径使用原接收者，私有路径也必须把同一对象交还它。
	if usesJSONTimeEncoder(receiver) {
		return view
	}
	var copy reflect.Value
	stream := jsonTimeStreamsValue(receiver)
	if stream {
		// 如果公开图中已有同一接收者，两个位置共享其省略状态；仅私有可见时保留业务方法的原输入。
		key, _ := jsonTimeReference(receiver)
		var found bool
		if copy, found = view.state.copies.refs[key]; !found {
			return view
		}
	} else {
		// 结构的值方法也可能修改内部映射或切片；统一走同一份快照的引用表。
		copy = normalizeJSONTimeValue(receiver, view.state.copies, false)
	}
	if v.Kind() == reflect.Interface {
		// 保留静态接口的方法集，避免 any 字段的省略条件获得动态类型的 IsZero。
		v = reflect.New(v.Type()).Elem()
		v.Set(copy)
		copy = v
	}
	return jsonTimeFieldView{copy, view.state, stream}
}

func (view jsonTimeFieldView) native() any {
	v := view.value
	normalized := view.normalized()
	// 私有提升路径在字段轮到编码时才产生副本；其中刚绑定的子字段仍需在原位置调用业务方法。
	fields := view.state.copies.fields
	if view.private && len(fields) != 0 && requiresJSONTimeProjection(normalized, make(map[jsonTimeVisit]bool), false, false, fields) {
		return jsonTimeFieldView{normalized, view.state, false}
	}
	// 编码接口值会失去字段的可取址性，恢复原位置实际可用的指针方法集。
	if v.Kind() != reflect.Pointer && v.Kind() != reflect.Interface && v.CanAddr() {
		if !normalized.CanAddr() {
			dst := reflect.New(normalized.Type()).Elem()
			dst.Set(normalized)
			normalized = dst
		}
		return normalized.Addr().Interface()
	}
	return normalized.Interface()
}

func (view jsonTimeFieldView) projectMap() reflect.Value {
	v := view.value
	t := reflect.MapOf(v.Type().Key(), reflect.TypeFor[jsonTimeFieldView]())
	if v.IsNil() {
		return reflect.Zero(t)
	}
	m := reflect.MakeMapWithSize(t, v.Len())
	it := v.MapRange()
	for it.Next() {
		m.SetMapIndex(it.Key(), reflect.ValueOf(view.child(it.Value(), false)))
	}
	return m
}

// 用非 nil 的空切片区分 omitempty 和 omitzero，不自行解析两种标准库的标签方言。
func jsonTimeOmits(tag reflect.StructTag, probe reflect.Value) bool {
	if tag.Get("json") == "" {
		return false
	}
	t := reflect.StructOf([]reflect.StructField{{Name: "Field", Tag: jsonTimeProbeTag(tag), Type: probe.Type()}})
	v := reflect.New(t).Elem()
	v.Field(0).Set(probe)
	wire, err := json.Marshal(v.Interface())
	return err == nil && string(wire) == "{}"
}

func (s *jsonTimeSchema) fill(dst reflect.Value, view jsonTimeFieldView) {
	for i, member := range s.members {
		v, err := view.value.FieldByIndexErr(member.index)
		if err != nil {
			continue
		}
		out := dst.Field(i)
		if member.indirect {
			out.Set(reflect.New(out.Type().Elem()))
			out = out.Elem()
		}
		out = out.Field(0)
		child := view.child(v, member.private).sharedOmissionReceiver()
		switch {
		case member.mapIn:
			if v.Kind() == reflect.Pointer {
				if v.IsNil() {
					continue
				}
				v = v.Elem()
				child.value = v
				out.Set(reflect.New(out.Type().Elem()))
				out = out.Elem()
			}
			out.Set(child.projectMap())
		case out.Type() == reflect.TypeFor[*jsonTimeOmitView]():
			// 旧模式按 Go 值判空，新模式则由实际编码器判断 JSON 值是否为空。
			empty := view.state.omitEmptyGoVal && member.omit && jsonTimeEmpty(v)
			if !empty || member.zeroFirst {
				out.Set(reflect.ValueOf(&jsonTimeOmitView{child, empty}))
			}
		default:
			out.Set(child.normalized())
		}
	}
}

func jsonTimeEmpty(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Array, reflect.Map, reflect.Slice, reflect.String:
		return v.Len() == 0
	case reflect.Struct:
		return false
	}
	return v.IsZero()
}
