package db

import (
	"bytes"
	"database/sql/driver"
	"fmt"
	"reflect"
	"time"
)

type recordSnapshotVisit = databaseValueVisit

// snapshotModelFields 只快照业务字段，避免复制模型锁、事务和请求上下文。
func snapshotModelFields(value reflect.Value) (map[string]any, error) {
	return snapshotSelectedModelFields(value, nil)
}

func snapshotSelectedModelFields(value reflect.Value, keep func(string) bool) (map[string]any, error) {
	metadata, err := loadModelMetadata(value.Type())
	if err != nil {
		return nil, err
	}
	return snapshotModelColumns(value, metadata, keep)
}

// 所有列都按相同规则校验；写后只需要保存生成列，其余列当场检查并丢弃。
func snapshotModelColumns(value reflect.Value, metadata modelMetadata, keep func(string) bool) (map[string]any, error) {
	var result map[string]any
	if keep == nil {
		result = make(map[string]any, len(metadata.fields))
	} else {
		result = make(map[string]any)
	}
	for _, field := range metadata.fields {
		if field.readOnly {
			continue
		}
		v := modelFieldValue(value, field.indexPath, false)
		retain := keep == nil || keep(field.column)
		snapshot, err := inspectRecordValue(v, make(map[recordSnapshotVisit]bool), retain)
		if err != nil {
			return nil, fmt.Errorf("%w: 字段 %s 无法快照: %w", ErrInvalidModel, field.column, err)
		}
		if retain {
			result[field.column] = snapshot
		}
	}
	return result, nil
}

// snapshotRecordValue 使用独立容器或 Valuer 的数据库值，防止可变字段原地修改漏检。
// 不能无损快照的字段明确报错，循环数据不会导致无限递归。
func snapshotRecordValue(value reflect.Value, visiting map[recordSnapshotVisit]bool) (any, error) {
	return inspectRecordValue(value, visiting, true)
}

func inspectRecordValue(value reflect.Value, visiting map[recordSnapshotVisit]bool, retain bool) (any, error) {
	if !value.IsValid() {
		return nil, nil
	}
	if value.Kind() == reflect.Interface {
		if value.IsNil() {
			return nil, nil
		}
		return inspectRecordValue(value.Elem(), visiting, retain)
	}
	if value.Kind() == reflect.Pointer || value.Kind() == reflect.Map || value.Kind() == reflect.Slice {
		if value.IsNil() {
			return nil, nil
		}
		visit := databaseReferenceVisit(value)
		if visiting[visit] {
			return nil, fmt.Errorf("字段包含循环引用")
		}
		visiting[visit] = true
		defer delete(visiting, visit)
	}
	if value.CanInterface() {
		valuer, ok := value.Interface().(driver.Valuer)
		if !ok && value.CanAddr() {
			valuer, ok = value.Addr().Interface().(driver.Valuer)
		}
		if ok {
			data, err := valuer.Value()
			if err != nil {
				return nil, err
			}
			if !driver.IsValue(data) {
				return nil, fmt.Errorf("取值器返回了非法数据库值 %T", data)
			}
			if _, binary := data.([]byte); !retain && binary {
				return nil, nil
			}
			return cloneDatabaseValue(data)
		}
		if value.Type() == reflect.TypeFor[time.Time]() {
			return value.Interface(), nil
		}
	}
	switch value.Kind() {
	case reflect.Pointer:
		return inspectRecordValue(value.Elem(), visiting, retain)
	case reflect.Struct:
		var result map[string]any
		if retain {
			result = make(map[string]any, value.NumField())
		}
		for i := 0; i < value.NumField(); i++ {
			field := value.Type().Field(i)
			if field.PkgPath != "" {
				return nil, fmt.Errorf("含私有状态的字段类型 %s 必须实现 driver.Valuer", value.Type())
			}
			item, err := inspectRecordValue(value.Field(i), visiting, retain)
			if err != nil {
				return nil, err
			}
			if retain {
				result[field.Name] = item
			}
		}
		return result, nil
	case reflect.Slice, reflect.Array:
		// 普通 BLOB 和具名字节切片只需独立的连续副本。具名元素仍可能自定义 Valuer。
		if value.Kind() == reflect.Slice && value.Type().Elem() == reflect.TypeFor[byte]() {
			if !retain {
				return nil, nil
			}
			return bytes.Clone(value.Bytes()), nil
		}
		var result []any
		if retain {
			result = make([]any, value.Len())
		}
		for i := 0; i < value.Len(); i++ {
			item, err := inspectRecordValue(value.Index(i), visiting, retain)
			if err != nil {
				return nil, err
			}
			if retain {
				result[i] = item
			}
		}
		return result, nil
	case reflect.Map:
		var result map[any]any
		if retain {
			result = make(map[any]any, value.Len())
		}
		iterator := value.MapRange()
		for iterator.Next() {
			key := iterator.Key()
			if key.Kind() == reflect.Pointer || key.Kind() == reflect.Interface {
				return nil, fmt.Errorf("快照不支持指针或接口作为映射键")
			}
			item, err := inspectRecordValue(iterator.Value(), visiting, retain)
			if err != nil {
				return nil, err
			}
			if retain {
				result[key.Interface()] = item
			}
		}
		return result, nil
	case reflect.Chan, reflect.Func, reflect.UnsafePointer:
		return nil, fmt.Errorf("不支持字段类型 %s", value.Type())
	default:
		if !retain {
			return nil, nil
		}
		return value.Interface(), nil
	}
}
