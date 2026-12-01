//go:build !goexperiment.jsonv2

package config

import (
	"encoding"
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// 旧版 encoding/json 未提供目标解码钩子，需在标准解码前检查其会丢弃的结构信息。
func decodeEnvironmentTarget(raw string, shape any, target reflect.Value) error {
	if !validateEnvironmentShape(shape, target.Elem().Type(), make(environmentStructFields)) {
		return ErrConfigEnvironmentType
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	return decoder.Decode(target.Interface())
}

// validateEnvironmentShape 仅检查标准解码器会静默丢失的结构信息，其余类型转换仍交由标准库。
func validateEnvironmentShape(input any, target reflect.Type, fields environmentStructFields) bool {
	for {
		if reflect.PointerTo(target).Implements(reflect.TypeFor[json.Unmarshaler]()) || target.Implements(reflect.TypeFor[json.Unmarshaler]()) {
			return true
		}
		if target.Kind() != reflect.Pointer {
			break
		}
		if input == nil {
			return true
		}
		target = target.Elem()
	}
	if input == nil {
		switch target.Kind() {
		case reflect.Interface, reflect.Map, reflect.Slice:
			return true
		}
		return false
	}
	switch value := input.(type) {
	case []any:
		if target.Kind() != reflect.Slice && target.Kind() != reflect.Array {
			return true
		}
		if target.Kind() == reflect.Array && len(value) != target.Len() {
			return false
		}
		for _, element := range value {
			if !validateEnvironmentShape(element, target.Elem(), fields) {
				return false
			}
		}
	case map[string]any:
		switch target.Kind() {
		case reflect.Map:
			if !environmentKeysUnique(value, target.Key()) {
				return false
			}
			for _, element := range value {
				if !validateEnvironmentShape(element, target.Elem(), fields) {
					return false
				}
			}
		case reflect.Struct:
			for key, element := range value {
				if field := fields.lookup(target, key); field != nil && !validateEnvironmentShape(element, field, fields) {
					return false
				}
			}
		}
	}
	return true
}

// environmentKeysUnique 保留独立整数键的原有写法，拒绝会映射到同一整数的两个成员。
func environmentKeysUnique(object map[string]any, key reflect.Type) bool {
	if len(object) < 2 || reflect.PointerTo(key).Implements(reflect.TypeFor[encoding.TextUnmarshaler]()) {
		return true
	}
	switch key.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return uniqueEnvironmentIntegers(object, key.Bits(), strconv.ParseInt)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return uniqueEnvironmentIntegers(object, key.Bits(), strconv.ParseUint)
	default:
		return true
	}
}

func uniqueEnvironmentIntegers[T int64 | uint64](object map[string]any, bits int, parse func(string, int, int) (T, error)) bool {
	seen := make(map[T]struct{}, len(object))
	for text := range object {
		value, err := parse(text, 10, bits)
		if _, duplicate := seen[value]; err != nil || duplicate {
			return false
		}
		seen[value] = struct{}{}
	}
	return true
}

type environmentField struct {
	name      string
	target    reflect.Type
	index     []int
	tagged    bool
	ambiguous bool
}

type environmentStructFields map[reflect.Type][]environmentField

// lookup 先匹配完整 JSON 名，再按声明顺序匹配大小写变体，和 encoding/json 保持一致。
func (fields environmentStructFields) lookup(target reflect.Type, name string) reflect.Type {
	options, known := fields[target]
	if !known {
		options = environmentFields(target)
		fields[target] = options
	}
	var folded reflect.Type
	for _, field := range options {
		if field.name == name {
			return field.target
		}
		if folded == nil && strings.EqualFold(field.name, name) {
			folded = field.target
		}
	}
	return folded
}

// environmentFields 按嵌入深度展开字段；同名时浅层优先，同层优先带显式 JSON 名的唯一字段。
func environmentFields(root reflect.Type) []environmentField {
	selected := make(map[string]environmentField)
	level := []environmentField{{target: root}}
	visited := make(map[reflect.Type]bool)
	for len(level) > 0 {
		var next []environmentField
		positions := make(map[reflect.Type]int)
		for _, parent := range level {
			if visited[parent.target] {
				continue
			}
			visited[parent.target] = true
			for field := range parent.target.Fields() {
				base := field.Type
				if base.Kind() == reflect.Pointer {
					base = base.Elem()
				}
				embedded := field.Anonymous && base.Kind() == reflect.Struct
				tag := field.Tag.Get("json")
				if !field.IsExported() && !embedded || tag == "-" {
					continue
				}
				name, _, _ := strings.Cut(tag, ",")
				if strings.IndexFunc(name, invalidEnvironmentTagRune) >= 0 {
					name = ""
				}
				index := append(slices.Clone(parent.index), field.Index...)
				if embedded && name == "" {
					if pos, exists := positions[base]; exists {
						next[pos].ambiguous = true
					} else {
						positions[base] = len(next)
						next = append(next, environmentField{target: base, index: index})
					}
					continue
				}
				tagged := name != ""
				if !tagged {
					name = field.Name
				}
				candidate := environmentField{name: name, target: field.Type, index: index, tagged: tagged, ambiguous: parent.ambiguous}
				previous, exists := selected[name]
				switch {
				case !exists || len(index) == len(previous.index) && tagged && !previous.tagged:
					selected[name] = candidate
				case len(index) == len(previous.index) && tagged == previous.tagged:
					previous.ambiguous = true
					selected[name] = previous
				}
			}
		}
		level = next
	}
	result := make([]environmentField, 0, len(selected))
	for _, field := range selected {
		if !field.ambiguous {
			result = append(result, field)
		}
	}
	slices.SortFunc(result, func(left, right environmentField) int { return slices.Compare(left.index, right.index) })
	return result
}

func invalidEnvironmentTagRune(character rune) bool {
	return !unicode.IsLetter(character) && !unicode.IsDigit(character) && !strings.ContainsRune("!#$%&()*+-./:;<=>?@[]^_{|}~ ", character)
}
