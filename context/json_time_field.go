package context

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"sync"
)

type jsonTimeFieldTag struct {
	tag       reflect.StructTag
	anonymous bool
	mapKey    reflect.Type
}

var jsonTimeFieldExpansion sync.Map

// format 必须是最后一个标签选项，由活动编码器按业务字段类型解释。
// 名称和省略探测使用不同的标记类型，只保留这些探测所需的选项。
func jsonTimeProbeTag(tag reflect.StructTag) reflect.StructTag {
	prefix, _, found := strings.Cut(tag.Get("json"), ",format:")
	if !found {
		return tag
	}
	if prefix == "-" {
		prefix = "-,"
	}
	return reflect.StructTag("json:" + strconv.Quote(prefix))
}

// 展开的结构字段直接贡献子字段，不会以一个独立值调用自己的编码器。
func expandsJSONTimeField(field reflect.StructField) bool {
	typ := field.Type
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	tag := field.Tag.Get("json")
	key := jsonTimeFieldTag{tag: field.Tag, anonymous: field.Anonymous}
	switch typ.Kind() {
	case reflect.Struct:
		if tag == "" {
			return field.Anonymous
		}
	case reflect.Map:
		if typ.Key().Kind() != reflect.String || !strings.Contains(tag, "embed") {
			return false
		}
		key.mapKey = typ.Key()
	default:
		return false
	}
	if tag == "-" || !field.Anonymous && !strings.Contains(tag, "embed") {
		return false
	}
	if known, ok := jsonTimeFieldExpansion.Load(key); ok {
		return known.(bool)
	}
	// 两种标准库对显式展开、引号和无效字段名的处理不同。只给标准库一个无方法的
	// 固定标记字段，按 tag 缓存它是否被展开，避免解析业务标签或调用业务编码器。
	marker := reflect.ValueOf(struct{ Promoted bool }{true})
	want := `{"Promoted":true}`
	if key.mapKey != nil {
		// 保留映射键的方法集让标准库判断展开资格。非空指针防止字段被省略，
		// 空映射保证探测不会调用任何业务键方法；展开时不贡献成员。
		marker = reflect.New(reflect.MapOf(key.mapKey, reflect.TypeFor[bool]()))
		want = "{}"
	}
	wrapper := reflect.StructOf([]reflect.StructField{{
		Name: "Marker", Type: marker.Type(), Tag: field.Tag, Anonymous: field.Anonymous,
	}})
	value := reflect.New(wrapper).Elem()
	value.Field(0).Set(marker)
	wire, err := json.Marshal(value.Interface())
	expanded := err == nil && string(wire) == want
	jsonTimeFieldExpansion.Store(key, expanded)
	return expanded
}
