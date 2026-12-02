package openapi

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
)

// 来源对象在整个解码期间保持存活；用其身份记录需要恢复的 Schema 字段，无须解析引用。
type inlineCountFields map[uintptr]map[int]uint64

type inlineCountProjection struct {
	fields  inlineCountFields
	invalid []string
}

func projectInlineCounts[T any](source any) (any, inlineCountFields, error) {
	if !containsSchemaCount(source, func(v any) bool {
		n, ok := v.(json.Number)
		return ok && needsExactOpenAPINumbers(n)
	}) {
		return source, nil, nil
	}
	p := inlineCountProjection{fields: make(inlineCountFields)}
	projected, _ := p.project(reflect.TypeFor[T](), source, false)
	if len(p.invalid) != 0 {
		slices.Sort(p.invalid)
		return projected, p.fields, fmt.Errorf("Schema 计数超出 uint64 整数范围：%s", strings.Join(p.invalid, "，"))
	}
	return projected, p.fields, nil
}

// BoolSchema 及三个私有映射容器会把整个子树先解到 any，再转回目标类型。
// 只在这些边界内沿已声明的 Go 字段投影，业务示例、扩展和引用均不参与。
func (p *inlineCountProjection) project(typ reflect.Type, source any, throughFloat bool) (any, bool) {
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	switch typ.Kind() {
	case reflect.Map, reflect.Slice, reflect.Array:
		return projectJSONChildren(source, func(_ string, child any) (any, bool) {
			return p.project(typ.Elem(), child, throughFloat)
		})
	case reflect.Struct:
		object := schemaObject(source)
		if object == nil {
			return source, false
		}
		switch typ {
		case reflect.TypeFor[openapi3.BoolSchema]():
			return p.project(reflect.TypeFor[openapi3.SchemaRef](), source, true)
		case reflect.TypeFor[openapi3.Responses](), reflect.TypeFor[openapi3.Paths](), reflect.TypeFor[openapi3.Callback]():
			element := reflect.TypeFor[openapi3.PathItem]()
			if typ == reflect.TypeFor[openapi3.Responses]() {
				element = reflect.TypeFor[openapi3.ResponseRef]()
			}
			return projectJSONChildren(source, func(key string, child any) (any, bool) {
				if strings.HasPrefix(key, "x-") {
					return child, false
				}
				return p.project(element, child, true)
			})
		}
		if strings.HasSuffix(typ.Name(), "Ref") {
			if ref, _ := object["$ref"].(string); ref != "" {
				return source, false
			}
			if field, ok := typ.FieldByName("Value"); ok {
				return p.project(field.Type, object, throughFloat)
			}
		}
		var projected map[string]any
		for _, field := range reflect.VisibleFields(typ) {
			key, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			child, present := object[key]
			if !present || !field.IsExported() || key == "" || key == "-" {
				continue
			}
			var next any
			var changed bool
			if throughFloat && typ == reflect.TypeFor[openapi3.Schema]() && schemaCountFields[key] != nil {
				next, changed = p.projectCount(object, field.Index[0], key, child)
			} else {
				next, changed = p.project(field.Type, child, throughFloat)
			}
			if changed {
				if projected == nil {
					projected = maps.Clone(object)
				}
				projected[key] = next
			}
		}
		if projected != nil {
			return projected, true
		}
	}
	return source, false
}

func (p *inlineCountProjection) projectCount(schema map[string]any, field int, key string, source any) (any, bool) {
	number, ok := source.(json.Number)
	if !ok || !needsExactOpenAPINumbers(number) {
		return source, false
	}
	n, err := strconv.ParseUint(number.String(), 10, 64)
	if err != nil {
		var valid bool
		n, valid = decimalSchemaCount(number)
		if !valid {
			p.invalid = append(p.invalid, key+"="+number.String())
			return source, false
		}
	}
	if numberRoundTrips(number, float64(n)) {
		return source, false
	}
	id := reflect.ValueOf(schema).Pointer()
	if p.fields[id] == nil {
		p.fields[id] = make(map[int]uint64)
	}
	p.fields[id][field] = n
	// 非零替身在解码时保留可选字段的存在性；解析引用和校验前恢复原值。
	return json.Number("1"), true
}

// 经过 any 的整数允许 1.0、1e2 等数学等价写法。规范化后负指数必有非零小数位；
// 只展开不超过 uint64 十进制位数的零，指数再长也不会放大内存占用。
func decimalSchemaCount(number json.Number) (uint64, bool) {
	decimal := canonicalDecimal(number.String())
	if decimal == "0" {
		return 0, true
	}
	digits, power, _ := strings.Cut(decimal, "e")
	zeros, err := strconv.Atoi(power)
	const uint64DecimalDigits = 20
	if err != nil || zeros < 0 || zeros > uint64DecimalDigits-len(digits) {
		return 0, false
	}
	value, err := strconv.ParseUint(digits+strings.Repeat("0", zeros), 10, 64)
	return value, err == nil
}
