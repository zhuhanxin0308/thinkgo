package log

import (
	"bytes"
	"cmp"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const logConflictPrefix = "[KEY_CONFLICT]"

func sanitizeLogMap(value reflect.Value, visiting map[logReference]int, budget *logContextBudget, depth int) map[string]any {
	if !budget.collection(value.Len()) {
		return nil
	}
	fields := make(map[string]any, value.Len())
	var named map[string][]any
	var unnamed []any
	iterator := value.MapRange()
	for iterator.Next() {
		key := iterator.Key()
		name, represented := logMapKey(key)
		if represented && !budget.text(name) {
			return nil
		}
		// 先限制原名的处理预算，再检查编码；不可编码的原名仍用于脱敏。
		represented = represented && utf8.ValidString(name)
		item := sanitizeLogReflectValue(iterator.Value(), name, visiting, budget, depth+1)
		if budget.exhausted {
			return nil
		}
		switch {
		case !represented:
			unnamed = append(unnamed, item)
		case key.Kind() == reflect.Interface && key.Elem().Type() != reflect.TypeFor[string]():
			// 混合键中只有具名字符串可投影到普通字符串的字段名。
			if named == nil {
				named = make(map[string][]any)
			}
			named[name] = append(named[name], item)
		default:
			fields[name] = item
		}
	}

	// 先占用所有业务字段名，再为普通字符串的同名分组分配占位名。
	var conflicts []string
	for name, values := range named {
		_, plain := fields[name]
		switch {
		case plain:
			conflicts = append(conflicts, name)
		case len(values) == 1:
			fields[name] = values[0]
		default:
			fields[name] = logConflictGroup(name, values, budget, depth)
		}
		if budget.exhausted {
			return nil
		}
	}
	slices.Sort(conflicts)
	next := 0
	for _, name := range conflicts {
		target := nextLogPlaceholder(fields, logConflictPrefix, &next)
		if !budget.text(target) {
			return nil
		}
		fields[target] = logConflictGroup(name, named[name], budget, depth)
		if budget.exhausted {
			return nil
		}
	}
	sortLogValues(unnamed)
	next = 0
	for _, item := range unnamed {
		target := nextLogPlaceholder(fields, logUnsupportedValue, &next)
		if !budget.text(target) {
			return nil
		}
		fields[target] = item
	}
	return fields
}

func nextLogPlaceholder(fields map[string]any, prefix string, next *int) string {
	for {
		name := prefix + "_" + strconv.Itoa(*next)
		*next = *next + 1
		if _, exists := fields[name]; !exists {
			return name
		}
	}
}

func logConflictGroup(name string, values []any, budget *logContextBudget, depth int) map[string]any {
	const keyField, valuesField = "key", "values"
	if !budget.visit(depth+1) || !budget.visit(depth+2) || !budget.visit(depth+2) ||
		!budget.text(keyField) || !budget.text(valuesField) || !budget.text(name) {
		return nil
	}
	budget.grouped = true
	sortLogValues(values)
	return map[string]any{keyField: name, valuesField: values}
}

// 排序只接触已经脱敏并可编码的值，每个值只编码一次。
func sortLogValues(values []any) {
	if len(values) < 2 {
		return
	}
	type entry struct {
		encoded []byte
		value   any
	}
	entries := make([]entry, len(values))
	for i, value := range values {
		encoded, _ := json.Marshal(value)
		entries[i] = entry{encoded: encoded, value: value}
	}
	slices.SortFunc(entries, func(left, right entry) int {
		if order := bytes.Compare(left.encoded, right.encoded); order != 0 {
			return order
		}
		return compareLogJSONTies(left.value, right.value)
	})
	for i, entry := range entries {
		values[i] = entry.value
	}
}

// JSON 相等时仍区分数值的原生类型、字符串的原始字节和嵌套值类型。
func compareLogJSONTies(left, right any) int {
	leftKind, rightKind := reflect.ValueOf(left).Kind(), reflect.ValueOf(right).Kind()
	if order := cmp.Compare(leftKind, rightKind); order != 0 {
		return order
	}
	switch a := left.(type) {
	case string:
		return strings.Compare(a, right.(string))
	case []any:
		return slices.CompareFunc(a, right.([]any), compareLogJSONTies)
	case map[string]any:
		b := right.(map[string]any)
		keys := slices.Sorted(maps.Keys(a))
		if order := slices.Compare(keys, slices.Sorted(maps.Keys(b))); order != 0 {
			return order
		}
		for _, key := range keys {
			if order := compareLogJSONTies(a[key], b[key]); order != 0 {
				return order
			}
		}
	case time.Time:
		b := right.(time.Time)
		aw, bw := a.Round(0), b.Round(0)
		if order := aw.Compare(bw); order != 0 {
			return order
		}
		if al, bl := a.Location(), b.Location(); al != bl {
			if order := strings.Compare(al.String(), bl.String()); order != 0 {
				return order
			}
			an, ao := a.Zone()
			bn, bo := b.Zone()
			if order := cmp.Compare(ao, bo); order != 0 {
				return order
			}
			if order := strings.Compare(an, bn); order != 0 {
				return order
			}
			// 同名且同刻的独立时区仍能在驱动视图中观察到指针身份。
			return cmp.Compare(reflect.ValueOf(al).Pointer(), reflect.ValueOf(bl).Pointer())
		}
		if a == aw && b != bw {
			return -1
		}
		if a != aw && b == bw {
			return 1
		}
		return a.Compare(b)
	}
	return 0
}
