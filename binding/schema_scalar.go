package binding

import (
	"encoding"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
)

func scalarJSONKind(kind reflect.Kind) bool {
	return kind >= reflect.Bool && kind <= reflect.Float64 && kind != reflect.Uintptr || kind == reflect.String
}

func collectionJSONKind(kind reflect.Kind) bool {
	return kind == reflect.Slice || kind == reflect.Array || kind == reflect.Map
}

func hasScalarTextEncoder(typ reflect.Type) bool {
	return typ.Implements(reflect.TypeFor[encoding.TextMarshaler]()) || hasTextAppender(typ)
}

// 值字段和数组元素继承父值的可寻址性。指针、切片、映射和 Optional 各自决定元素如何编码。
// 仅为确实会因指针接收者而改变响应的类型区分计划，其他组件和递归引用可继续复用。
func (compiler *nodeCompiler) addressChangesEncoding(typ reflect.Type) bool {
	if sensitive, ok := compiler.sensitive[typ]; ok {
		return sensitive
	}
	sensitive := false
	switch {
	case scalarJSONKind(typ.Kind()) || collectionJSONKind(typ.Kind()):
		pointer := reflect.PointerTo(typ)
		sensitive = !hasScalarTextEncoder(typ) && hasScalarTextEncoder(pointer) ||
			!hasTextAppender(typ) && hasTextAppender(pointer) ||
			!hasStreamJSONEncoder(typ) && hasStreamJSONEncoder(pointer)
		// 定长数组同时继承父值的可寻址性，并将其传给元素。
		if typ.Kind() == reflect.Array && !sensitive {
			sensitive = compiler.addressChangesEncoding(typ.Elem())
		}
	case typ.Kind() == reflect.Struct && !reflect.PointerTo(typ).Implements(optionalInterface):
		for field := range typ.Fields() {
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if field.IsExported() && name != "-" && compiler.addressChangesEncoding(field.Type) {
				sensitive = true
				break
			}
		}
	}
	compiler.sensitive[typ] = sensitive
	return sensitive
}

// 值接收者的文本编码不依赖响应位置的可寻址性。仅在递归契约检查通过后
// 投影，以保留原有的递归限制和请求方向的对象绑定及默认值检查。
func (compiler *nodeCompiler) projectResponseValueTextStructs() {
	const (
		visiting = iota + 1
		finite
		recursive
	)
	state := make(map[*node]int)
	var containsCycle func(*node) bool
	containsCycle = func(plan *node) bool {
		if plan == nil || state[plan] == finite {
			return false
		}
		if state[plan] == visiting || state[plan] == recursive {
			return true
		}
		state[plan] = visiting
		if containsCycle(plan.elem) {
			state[plan] = recursive
			return true
		}
		for _, item := range plan.fields {
			if containsCycle(item.node) {
				state[plan] = recursive
				return true
			}
		}
		state[plan] = finite
		return false
	}
	for _, plan := range compiler.nodes {
		if responseValueTextStruct(plan) && !containsCycle(plan) {
			plan.wireTextStruct = true
		}
	}
}

func responseValueTextStruct(plan *node) bool {
	// 包含流式 JSON 接收者时保留既有推导，不假设 MarshalText 决定输出形状。
	return plan.typ.Kind() == reflect.Struct && !plan.optional && !plan.text &&
		plan.typ.Implements(reflect.TypeFor[encoding.TextMarshaler]()) && !hasStreamJSONEncoder(reflect.PointerTo(plan.typ))
}

func (plan *node) binarySchema() bool { return plan.binary && plan.elem == nil && !plan.schemaText }

// 默认值先用请求规则绑定一次。类型图完整后，将含有自定义编码的默认值按其响应位置编码，
// 保留复合值内的字段及容器语义，避免为推导契约再次调用业务解码器。
func (compiler *nodeCompiler) projectResponseDefaults() error {
	for _, plan := range compiler.nodes {
		for index := range plan.fields {
			item := &plan.fields[index]
			if item.defaultProbe == nil {
				continue
			}
			value := *item.defaultProbe
			item.defaultProbe = nil
			if !hasResponseProjectedCodec(item.node, make(map[*node]bool)) {
				continue
			}
			if item.node.addressable {
				value = value.Addr()
			}
			encoded, err := json.Marshal(value.Interface())
			if err != nil {
				return fmt.Errorf("%w: 字段 %s 默认值无法编码: %v", ErrDefinition, item.goName, err)
			}
			item.defaultValue = json.RawMessage(encoded)
		}
	}
	return nil
}

func hasResponseProjectedCodec(plan *node, seen map[*node]bool) bool {
	if plan == nil || seen[plan] {
		return false
	}
	seen[plan] = true
	if (scalarJSONKind(plan.typ.Kind()) || collectionJSONKind(plan.typ.Kind())) && (plan.text || plan.schemaText) ||
		plan.wireTextStruct || hasResponseProjectedCodec(plan.elem, seen) {
		return true
	}
	for _, item := range plan.fields {
		if hasResponseProjectedCodec(item.node, seen) {
			return true
		}
	}
	return false
}
