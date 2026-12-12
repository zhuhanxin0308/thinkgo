package openapi

import (
	"bytes"
	"encoding/json"
	"maps"
	"math/big"
	"reflect"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
)

// decodeOpenAPISnapshot 将来源 JSON 与文档库的结构一同保留。仅绑定器生成的定义可含超过
// float64 范围的数值边界；临时结构不参与实例校验或导出。
func decodeOpenAPISnapshot[T any](data []byte, generated bool) (T, error) {
	var value T
	var exact any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&exact); err != nil {
		return value, err
	}
	structure, counts, countErr := projectInlineCounts[T](exact)
	if len(counts) != 0 {
		var err error
		if data, err = json.Marshal(structure); err != nil {
			return value, err
		}
	}
	if err := json.Unmarshal(data, &value); err != nil {
		if !generated {
			return value, err
		}
		structure, changed := loadableOpenAPINumbers(structure)
		if !changed {
			return value, err
		}
		projection, err := json.Marshal(structure)
		if err != nil {
			return value, err
		}
		var fresh T
		if err := json.Unmarshal(projection, &fresh); err != nil {
			return value, err
		}
		value = fresh
	}
	if countErr != nil {
		return value, countErr
	}
	snapshotRestorer{counts: counts, literals: true}.restore(reflect.ValueOf(&value).Elem(), exact)
	return value, nil
}

// loadableOpenAPINumbers 只为第三方结构解码器投影越界数字，精确来源始终保持独立。
func loadableOpenAPINumbers(value any) (any, bool) {
	return projectOpenAPINumbers(value, func(v json.Number) (any, bool) {
		if _, err := v.Float64(); err != nil {
			return json.Number("0"), true
		}
		return v, false
	}, nil)
}

// projectOpenAPINumbers 仅复制被改动的路径，保留来源 JSON 供输出和实例校验。
func projectOpenAPINumbers(value any, number func(json.Number) (any, bool), object func(map[string]any, map[string]any)) (any, bool) {
	if v, ok := value.(json.Number); ok {
		return number(v)
	}
	projected, changed := projectJSONChildren(value, func(_ string, child any) (any, bool) {
		return projectOpenAPINumbers(child, number, object)
	})
	if changed && object != nil {
		if original, ok := value.(map[string]any); ok {
			object(schemaObject(projected), original)
		}
	}
	return projected, changed
}

func projectJSONChildren(value any, visit func(string, any) (any, bool)) (any, bool) {
	switch v := value.(type) {
	case map[string]any:
		var replacement map[string]any
		for key, child := range v {
			if next, changed := visit(key, child); changed {
				if replacement == nil {
					replacement = maps.Clone(v)
				}
				replacement[key] = next
			}
		}
		if replacement != nil {
			return replacement, true
		}
	case []any:
		var replacement []any
		for i, child := range v {
			if next, changed := visit("", child); changed {
				if replacement == nil {
					replacement = slices.Clone(v)
				}
				replacement[i] = next
			}
		}
		if replacement != nil {
			return replacement, true
		}
	}
	return value, false
}

// 注册时恢复扩展、默认值和示例；冻结时仅恢复经过投影的计数，保留文档库原生的样本类型。
type snapshotRestorer struct {
	counts   inlineCountFields
	literals bool
}

func (r snapshotRestorer) restore(target reflect.Value, exact any) {
	if exact == nil {
		return
	}
	switch target.Kind() {
	case reflect.Interface:
		if r.literals && target.Type().NumMethod() == 0 {
			target.Set(reflect.ValueOf(exact))
		}
	case reflect.Pointer:
		if target.IsNil() {
			return
		}
		// 这些类型以私有映射保留条目，Map 暴露可访问的条目值。
		switch object := target.Interface().(type) {
		case *openapi3.Responses:
			r.restoreMap(reflect.ValueOf(object.Map()), schemaObject(exact))
		case interface {
			Map() map[string]*openapi3.PathItem
		}:
			r.restoreMap(reflect.ValueOf(object.Map()), schemaObject(exact))
		}
		r.restore(target.Elem(), exact)
	case reflect.Struct:
		if target.Type() == reflect.TypeFor[openapi3.BoolSchema]() {
			// schema 与布尔值共用同一 JSON 位置，内联时没有额外的字段名。
			r.restore(target.FieldByName("Schema"), exact)
			return
		}
		r.restoreFields(target, schemaObject(exact))
		if target.Type() == reflect.TypeFor[openapi3.Schema]() {
			for index, count := range r.counts[reflect.ValueOf(schemaObject(exact)).Pointer()] {
				reflect.Indirect(target.Field(index)).SetUint(count)
			}
			if r.literals {
				restoreSchemaBounds(target.Addr().Interface().(*openapi3.Schema), schemaObject(exact))
			}
		}
	case reflect.Map:
		r.restoreMap(target, schemaObject(exact))
	case reflect.Slice, reflect.Array:
		if list, ok := exact.([]any); ok && target.Len() == len(list) {
			for index, value := range list {
				r.restore(target.Index(index), value)
			}
		}
	}
}

// restoreSchemaBounds 把无法由字段忠实序列化的标准数值直接保存在 Schema 的同名 JSON 键。
// 这样手写 Schema 原本的浮点字段仍以注册时的值为准，组件比较、引用和冻结均复用同一来源。
func restoreSchemaBounds(schema *openapi3.Schema, source map[string]any) {
	restore := func(key string, field **float64) {
		number, ok := source[key].(json.Number)
		if !ok || *field == nil {
			return
		}
		if numberRoundTrips(number, **field) {
			return
		}
		if schema.Extensions == nil {
			schema.Extensions = make(map[string]any)
		}
		schema.Extensions[key] = number
		*field = nil
	}
	restore("minimum", &schema.Min)
	restore("maximum", &schema.Max)
	restore("exclusiveMinimum", &schema.ExclusiveMin.Value)
	restore("exclusiveMaximum", &schema.ExclusiveMax.Value)
	restore("multipleOf", &schema.MultipleOf)
}

// numberRoundTrips 以 JSON 的十进制数值判断往返是否损失精度，等价的 1、1.0、1e0
// 继续共用原来的组件表示。下溢到零时无需展开可能极长的十进制指数。
func numberRoundTrips(number json.Number, value float64) bool {
	encoded, _ := json.Marshal(value)
	if string(encoded) == number.String() {
		return true
	}
	if value == 0 {
		mantissa := number.String()
		if i := strings.IndexAny(mantissa, "eE"); i >= 0 {
			mantissa = mantissa[:i]
		}
		return !strings.ContainsAny(mantissa, "123456789")
	}
	return canonicalDecimal(number.String()) == canonicalDecimal(string(encoded))
}

// 仅处理已解码的合法 JSON 数字。系数去掉首尾零，指数只按原文字数存储，不展开十的幂。
func canonicalDecimal(number string) string {
	mantissa, exponent := number, ""
	if i := strings.IndexAny(number, "eE"); i >= 0 {
		mantissa, exponent = number[:i], number[i+1:]
	}
	mantissa, negative := strings.CutPrefix(mantissa, "-")
	integer, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(integer+fraction, "0")
	if digits == "" {
		return "0"
	}
	coefficient := strings.TrimRight(digits, "0")
	var power big.Int
	if exponent != "" {
		power.SetString(exponent, 10)
	}
	power.Add(&power, big.NewInt(int64(len(digits)-len(coefficient)-len(fraction))))
	if negative {
		coefficient = "-" + coefficient
	}
	return coefficient + "e" + power.String()
}

// 一般组件按原序列化内容直接比较。只有写法不同时才比较标准数值断言和默认值，
// 示例、扩展、规则原文及其他业务字段继续按原内容比较。
func sameSchemaComponent(first, next *openapi3.SchemaRef) (bool, error) {
	a, err := json.Marshal(first)
	if err != nil {
		return false, err
	}
	b, err := json.Marshal(next)
	if err != nil || bytes.Equal(a, b) {
		return err == nil, err
	}
	var x, y any
	for _, item := range []struct {
		wire   []byte
		target *any
	}{{a, &x}, {b, &y}} {
		decoder := json.NewDecoder(bytes.NewReader(item.wire))
		decoder.UseNumber()
		if err := decoder.Decode(item.target); err != nil {
			return false, err
		}
		normalizeComponentNumbers(*item.target)
	}
	return reflect.DeepEqual(x, y), nil
}

func normalizeComponentNumbers(value any) {
	schema := schemaObject(value)
	for _, key := range []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf"} {
		if v, ok := schema[key].(json.Number); ok {
			schema[key] = json.Number(canonicalDecimal(v.String()))
		}
	}
	if v, exists := schema["default"]; exists {
		schema["default"] = normalizeDefaultNumbers(v)
	}
	visitSchemaChildren(schema, normalizeComponentNumbers)
}

// 默认值可以是复合 JSON 数据，只有数字的等价表示可以互换，数组顺序仍属于合同。
func normalizeDefaultNumbers(value any) any {
	switch v := value.(type) {
	case json.Number:
		return json.Number(canonicalDecimal(v.String()))
	case map[string]any:
		for key, child := range v {
			v[key] = normalizeDefaultNumbers(child)
		}
	case []any:
		for i, child := range v {
			v[i] = normalizeDefaultNumbers(child)
		}
	}
	return value
}

func (r snapshotRestorer) restoreFields(target reflect.Value, exact map[string]any) {
	if exact == nil {
		return
	}
	typ := target.Type()
	for index := range target.NumField() {
		field := target.Field(index)
		if !field.CanSet() {
			continue
		}
		definition := typ.Field(index)
		name, _, _ := strings.Cut(definition.Tag.Get("json"), ",")
		switch {
		case definition.Name == "Extensions" && field.Kind() == reflect.Map:
			// 扩展在对象层平铺，保持解码器已选出的扩展名。
			if r.literals {
				r.restoreMap(field, exact)
			}
		case definition.Name == "Value" && strings.HasSuffix(typ.Name(), "Ref"):
			// 内联引用的 Value 直接使用引用对象的 JSON 数据。
			r.restore(field, exact)
		case name == "" && definition.Anonymous:
			r.restore(field, exact)
		case name != "-":
			if name == "" {
				name = definition.Name
			}
			r.restore(field, exact[name])
		}
	}
}

func (r snapshotRestorer) restoreMap(target reflect.Value, exact map[string]any) {
	if exact == nil || target.Type().Key().Kind() != reflect.String {
		return
	}
	entries := target.MapRange()
	for entries.Next() {
		value := exact[entries.Key().String()]
		if value == nil {
			continue
		}
		entry := entries.Value()
		if entry.Kind() == reflect.Pointer {
			r.restore(entry, value)
			continue
		}
		// 映射中的结构体和接口值不可寻址，恢复到副本后写回。
		copied := reflect.New(entry.Type()).Elem()
		copied.Set(entry)
		r.restore(copied, value)
		target.SetMapIndex(entries.Key(), copied)
	}
}
