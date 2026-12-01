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
	bindings       jsonTimeCopies
	omitEmptyGoVal bool
	omitZero       bool
}

type jsonTimeFieldView struct {
	value   reflect.Value
	state   *jsonTimeEncoding
	private bool
}

func (p jsonTimeProjection) root(omitEmptyGoVal, omitZero bool) jsonTimeFieldView {
	copies := jsonTimeCopies{refs: maps.Clone(p.copies.refs), fields: maps.Clone(p.copies.fields)}
	if copies.refs == nil {
		copies = jsonTimeCopies{
			refs: make(map[jsonTimeVisit]reflect.Value), fields: make(map[jsonTimeVisit]reflect.Value), onlyTimes: true,
		}
	}
	// 省略方法只复用已建好的公开快照。输出私有时间时临时创建的副本不拥有业务接收者。
	bindings := jsonTimeCopies{refs: p.copies.refs, fields: copies.fields}
	state := &jsonTimeEncoding{path: make(map[jsonTimeVisit]bool), copies: copies, bindings: bindings, omitEmptyGoVal: omitEmptyGoVal, omitZero: omitZero}
	return jsonTimeFieldView{p.value, state, false}
}

func (view jsonTimeFieldView) child(v reflect.Value, crosses bool) jsonTimeFieldView {
	private := view.private || crosses
	if private {
		if copy := view.state.bindings.snapshot(v); copy.IsValid() {
			v, private = copy, false
		}
	}
	if len(view.state.copies.fields) != 0 && v.CanAddr() {
		if original, found := view.state.copies.fields[jsonTimeFieldAddress(v)]; found {
			v = original.Elem()
		}
	}
	return jsonTimeFieldView{v, view.state, private}
}

type jsonTimeOmitView struct {
	jsonTimeFieldView
	omitEmpty bool
	emptyOnly bool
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
	if seen[t] || t == jsonTimeType || t == jsonTimePointerType {
		return false
	}
	seen[t] = true
	if jsonTimeCanStream(t) || jsonTimePointerEncoder(t) {
		return true
	}
	switch t.Kind() {
	case reflect.Interface:
		return true
	case reflect.Pointer:
		return jsonTimePotentialType(t.Elem(), seen)
	case reflect.Slice, reflect.Array, reflect.Map:
		return jsonTimeHasIsZero(t) || jsonTimePotentialType(t.Elem(), seen)
	case reflect.Struct:
		// 可携带时间的业务对象在原位置判定省略。普通标量保持原字段类型和 string 等编码选项。
		if jsonTimeHasIsZero(t) {
			return true
		}
		for i := range t.NumField() {
			f := t.Field(i)
			if jsonTimeVisible(f) && f.Tag.Get("json") != "-" &&
				(!f.IsExported() && f.Type.Kind() == reflect.Pointer || jsonTimePotentialType(f.Type, seen)) {
				return true
			}
		}
	default:
		return jsonTimePointerZeroScalar(t)
	}
	return false
}

func jsonTimePointerZeroScalar(t reflect.Type) bool {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Bool, reflect.String, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr, reflect.Float32, reflect.Float64:
		return !t.Implements(jsonTimeIsZeroType) && reflect.PointerTo(t).Implements(jsonTimeIsZeroType)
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

func requiresJSONTimeProjection(v reflect.Value, seen map[jsonTimeVisit]bool, private, expanded bool, bindings jsonTimeCopies) bool {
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
	if private && bindings.snapshot(v).IsValid() {
		return true
	}
	if len(bindings.fields) != 0 && v.CanAddr() {
		if _, bound := bindings.fields[jsonTimeFieldAddress(v)]; bound {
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
		return !v.IsNil() && requiresJSONTimeProjection(v.Elem(), seen, private, expanded, bindings)
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			if requiresJSONTimeProjection(v.Index(i), seen, private, false, bindings) {
				return true
			}
		}
	case reflect.Map:
		it := v.MapRange()
		for it.Next() {
			if requiresJSONTimeProjection(it.Value(), seen, private, false, bindings) {
				return true
			}
		}
	case reflect.Struct:
		for _, field := range jsonTimeSchemaFor(v.Type()).members {
			member, err := v.FieldByIndexErr(field.index)
			if err == nil && requiresJSONTimeProjection(member, seen, private || field.private, field.mapIn, bindings) {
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
	return v.root(true, false).MarshalJSON()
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
	return (!view.emptyOnly || view.state.omitZero) && view.zero() || view.omitEmpty && jsonTimeEmpty(view.value)
}

func (view *jsonTimeOmitView) zero() bool {
	v := view.value
	if (v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface) && v.IsNil() {
		return true
	}
	t := jsonTimeIsZeroType
	if v.Type().Implements(t) && v.CanInterface() {
		if v.Kind() == reflect.Interface && v.Elem().Kind() == reflect.Pointer && v.Elem().IsNil() {
			return true
		}
		return v.Interface().(interface{ IsZero() bool }).IsZero()
	}
	if reflect.PointerTo(v.Type()).Implements(t) && v.CanInterface() {
		boxed := !v.CanAddr()
		if boxed {
			copy := reflect.New(v.Type()).Elem()
			copy.Set(v)
			v = copy
		}
		zero := v.Addr().Interface().(interface{ IsZero() bool }).IsZero()
		if boxed && jsonTimeV2 {
			// 新标准库在同一临时值上继续编码。记录登记结果，同时保留原位置的按值方法集。
			view.value = reflect.ValueOf(v.Interface())
		}
		return zero
	}
	return v.IsZero()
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
	if !fallback && v.CanInterface() {
		if !mayProjectJSONTime(v.Type()) {
			return write(view.native())
		}
		if !requiresJSONTimeProjection(v, make(map[jsonTimeVisit]bool), view.private, false, view.state.bindings) {
			// 此处无需再改写时间或重绑定字段，由原生编码器直接询问该对象的业务方法。
			view.private = false
			return write(view.native())
		}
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
		t := schema.typ
		if v.CanAddr() && schema.addressable != nil {
			t = schema.addressable
		}
		dst := reflect.New(t).Elem()
		if schema.ordered {
			fields, err := schema.marshalInOrder(dst, view)
			if err != nil {
				return err
			}
			return write(fields)
		}
		for i, member := range schema.members {
			member.fill(dst.Field(i), view)
		}
		if v.CanAddr() {
			return write(dst.Addr().Interface())
		}
		return write(dst.Interface())
	}
	return write(nil)
}

func (view jsonTimeFieldView) normalized() reflect.Value {
	if view.private {
		return view.state.copies.clone(view.value, false)
	}
	return view.value
}

// 私有字段若指回已拍摄的公开数据，使用同一接收者；其余业务对象仍在原位置判定省略。
func (bindings jsonTimeCopies) snapshot(v reflect.Value) reflect.Value {
	if len(bindings.refs) == 0 || !v.CanInterface() {
		return reflect.Value{}
	}
	receiver := v
	if v.Kind() == reflect.Interface {
		receiver = v.Elem()
	}
	if !receiver.IsValid() {
		return reflect.Value{}
	}
	key, ok := jsonTimeReference(receiver)
	copy := bindings.refs[key]
	if !ok && receiver.CanAddr() {
		key, _ = jsonTimeReference(receiver.Addr())
		if ptr := bindings.refs[key]; ptr.IsValid() {
			copy = ptr.Elem()
		}
	}
	if copy.IsValid() && v.Kind() == reflect.Interface {
		// 保留静态接口的方法集，避免 any 获得动态类型的 IsZero。
		v = reflect.New(v.Type()).Elem()
		v.Set(copy)
		copy = v
	}
	return copy
}

func (view jsonTimeFieldView) native() any {
	v := view.value
	normalized := view.normalized()
	// 私有提升路径在字段轮到编码时才产生副本；其中刚绑定的子字段仍需在原位置调用业务方法。
	bindings := view.state.bindings
	if view.private && len(bindings.fields) != 0 && requiresJSONTimeProjection(normalized, make(map[jsonTimeVisit]bool), false, false, bindings) {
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

// 旧编码器不能对绑定标量的指针应用原标量的 omitempty。等前字段实际编码完成后，
// 才读取下一个原字段。键、标签、业务方法和转义仍由标准库在各自的单字段结构上处理。
func (s *jsonTimeSchema) marshalInOrder(dst reflect.Value, view jsonTimeFieldView) (json.RawMessage, error) {
	var object, field bytes.Buffer
	encoder := json.NewEncoder(&field)
	encoder.SetEscapeHTML(false)
	object.WriteByte('{')
	for i, member := range s.members {
		slot := member.fill(dst.Field(i), view)
		if !slot.IsValid() {
			continue
		}
		if view.value.CanAddr() || member.indirect {
			slot = slot.Addr()
		}
		if err := encoder.Encode(slot.Interface()); err != nil {
			return nil, err
		}
		encoded := bytes.TrimSuffix(field.Bytes(), []byte{'\n'})
		if len(encoded) > len("{}") {
			if object.Len() > 1 {
				object.WriteByte(',')
			}
			object.Write(encoded[1 : len(encoded)-1])
		}
		field.Reset()
	}
	object.WriteByte('}')
	return object.Bytes(), nil
}

func (member jsonTimeMember) fill(slot reflect.Value, view jsonTimeFieldView) reflect.Value {
	v, err := view.value.FieldByIndexErr(member.index)
	if err != nil {
		return reflect.Value{}
	}
	if member.indirect {
		slot.Set(reflect.New(slot.Type().Elem()))
		slot = slot.Elem()
	}
	out := slot.Field(0)
	child := view.child(v, member.private)
	switch {
	case member.nativeScalar:
		// 旧编码器先判 omitempty，再由真正的字段接收者执行 omitzero。
		if member.omit && jsonTimeEmpty(child.value) {
			return reflect.Value{}
		}
		if out.Type() == child.value.Type() {
			out.Set(child.value)
		} else {
			out.Set(child.value.Addr())
		}
	case member.mapIn:
		if v.Kind() == reflect.Pointer {
			if v.IsNil() {
				return reflect.Value{}
			}
			v = v.Elem()
			child.value = v
			out.Set(reflect.New(out.Type().Elem()))
			out = out.Elem()
		}
		out.Set(child.projectMap())
	case out.Type() == reflect.TypeFor[*jsonTimeOmitView]():
		// 旧模式按 Go 值判空，新模式则由实际编码器判断 JSON 值是否为空。
		omit := view.state.omitEmptyGoVal && member.omit
		if !omit || member.zeroFirst || member.emptyOnly || !jsonTimeEmpty(v) {
			out.Set(reflect.ValueOf(&jsonTimeOmitView{child, omit, member.emptyOnly}))
		}
	default:
		out.Set(child.normalized())
	}
	return slot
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
