package openapi

import (
	"context"
	"errors"
	"reflect"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
)

func (p *exactDocumentPlan) mute(enabled bool) {
	for _, set := range p.muteSamples {
		set(enabled)
	}
}

func skippedDocumentPaths(err error) map[string]bool {
	result := make(map[string]bool)
	walkValidationErrors(err, func(err error) {
		switch e := err.(type) {
		case *openapi3.PathMustStartWithSlashError:
			result[e.Path] = true
		case *openapi3.ConflictingPathsError:
			// kin 在第二条路径处报错，Path1 保存当前被跳过的键。
			result[e.Path1] = true
		}
	})
	return result
}

func attachSampleReports(err error, reports map[*openapi3.Origin]error) {
	walkValidationErrors(err, func(err error) {
		var sample *openapi3.SchemaValueError
		switch e := err.(type) {
		case *openapi3.DefaultViolatesSchema:
			sample = &e.SchemaValueError
		case *openapi3.ExampleViolatesSchema:
			sample = &e.SchemaValueError
		default:
			return
		}
		cause, marked := reports[sample.Origin]
		if !marked {
			return
		}
		switch named := sample.Cause.(type) {
		case *openapi3.ParameterExampleValidationError:
			named.Cause = cause
		case *openapi3.MediaTypeExampleValidationError:
			named.Cause = cause
		default:
			sample.Cause = cause
		}
		sample.Origin = nil
	})
}

// validateNativeStructure 原生（非精确）路径的结构校验。0.153 起样本错误的诊断会
// 固化真实 Schema，把非 x- 扩展一并展示；而样本失败时这些扩展的结构错误本就被抑制。
// 因此先移除 Schema 的非 x- 扩展再校验：仍有错误则其诊断已不含扩展噪声；若全部通过，
// 说明唯一的错误来自扩展本身，恢复扩展并静音样本后重查，只报告扩展结构错误，
// 避免再次触发业务回调。
func validateNativeStructure(ctx context.Context, document *openapi3.T) error {
	restore := stripDocumentSchemaExtensions(document)
	structure := document.Validate(ctx, openapi3.EnableMultiError())
	if restore == nil {
		return structure
	}
	restore()
	if structure != nil {
		return structure
	}
	unmute := muteDocumentSamples(document)
	structure = document.Validate(ctx, openapi3.EnableMultiError())
	unmute()
	return structure
}

// stripDocumentSchemaExtensions 移除 Schema 的非 x- 扩展，未改动时返回 nil。
// x- 扩展与业务数据不受影响；只作用于实际 Schema，示例/默认值里的数据不被改写。
func stripDocumentSchemaExtensions(document *openapi3.T) func() {
	saved := make(map[*openapi3.Schema]map[string]any)
	seen := make(map[any]bool)
	var walk func(v reflect.Value)
	walk = func(v reflect.Value) {
		switch v.Kind() {
		case reflect.Pointer:
			if v.IsNil() {
				return
			}
			object := v.Interface()
			if seen[object] {
				return
			}
			seen[object] = true
			switch container := object.(type) {
			case *openapi3.Responses:
				for _, item := range container.Map() {
					walk(reflect.ValueOf(item))
				}
				return
			case interface {
				Map() map[string]*openapi3.PathItem
			}:
				for _, item := range container.Map() {
					walk(reflect.ValueOf(item))
				}
				return
			}
			if schema, ok := object.(*openapi3.Schema); ok {
				var kept map[string]any
				for name, value := range schema.Extensions {
					if strings.HasPrefix(name, "x-") {
						if kept == nil {
							kept = make(map[string]any)
						}
						kept[name] = value
					}
				}
				if len(kept) != len(schema.Extensions) {
					saved[schema] = schema.Extensions
					schema.Extensions = kept
				}
			}
			walk(v.Elem())
		case reflect.Struct:
			for i := range v.NumField() {
				field := v.Type().Field(i)
				if field.IsExported() && field.Name != "Extensions" && field.Name != "Origin" {
					walk(v.Field(i))
				}
			}
		case reflect.Map:
			if v.Type().Key().Kind() != reflect.String {
				return
			}
			for _, key := range v.MapKeys() {
				walk(v.MapIndex(key))
			}
		case reflect.Slice:
			for i := range v.Len() {
				walk(v.Index(i))
			}
		}
	}
	walk(reflect.ValueOf(document))
	if len(saved) == 0 {
		return nil
	}
	return func() {
		for schema, extensions := range saved {
			schema.Extensions = extensions
		}
	}
}

// muteDocumentSamples 暂时清空默认值与示例，返回恢复函数，供结构重查时不再运行实例回调。
func muteDocumentSamples(document *openapi3.T) func() {
	var restores []func()
	muteAny := func(p *any) {
		if *p != nil {
			saved := *p
			*p = nil
			restores = append(restores, func() { *p = saved })
		}
	}
	seen := make(map[any]bool)
	var walk func(v reflect.Value)
	walk = func(v reflect.Value) {
		switch v.Kind() {
		case reflect.Pointer:
			if v.IsNil() {
				return
			}
			object := v.Interface()
			if seen[object] {
				return
			}
			seen[object] = true
			switch container := object.(type) {
			case *openapi3.Responses:
				for _, item := range container.Map() {
					walk(reflect.ValueOf(item))
				}
				return
			case interface {
				Map() map[string]*openapi3.PathItem
			}:
				for _, item := range container.Map() {
					walk(reflect.ValueOf(item))
				}
				return
			}
			switch node := object.(type) {
			case *openapi3.Schema:
				muteAny(&node.Default)
				muteAny(&node.Example)
				if node.Examples != nil {
					saved := node.Examples
					node.Examples = nil
					restores = append(restores, func() { node.Examples = saved })
				}
			case *openapi3.Parameter:
				muteAny(&node.Example)
				if node.Examples != nil {
					saved := node.Examples
					node.Examples = nil
					restores = append(restores, func() { node.Examples = saved })
				}
			case *openapi3.MediaType:
				muteAny(&node.Example)
				if node.Examples != nil {
					saved := node.Examples
					node.Examples = nil
					restores = append(restores, func() { node.Examples = saved })
				}
			}
			walk(v.Elem())
		case reflect.Struct:
			for i := range v.NumField() {
				field := v.Type().Field(i)
				if field.IsExported() && field.Name != "Extensions" && field.Name != "Origin" {
					walk(v.Field(i))
				}
			}
		case reflect.Map:
			if v.Type().Key().Kind() != reflect.String {
				return
			}
			for _, key := range v.MapKeys() {
				walk(v.MapIndex(key))
			}
		case reflect.Slice:
			for i := range v.Len() {
				walk(v.Index(i))
			}
		}
	}
	walk(reflect.ValueOf(document))
	return func() {
		for _, restore := range restores {
			restore()
		}
	}
}

func walkValidationErrors(err error, visit func(error)) {
	for err != nil {
		if group, ok := err.(openapi3.MultiError); ok {
			for _, child := range group {
				walkValidationErrors(child, visit)
			}
			return
		}
		next := errors.Unwrap(err)
		visit(err)
		err = next
	}
}

// 复制已解析的文档结构并保留指针身份，实例和扩展始终只读。普通持有者只需复制到 Schema 入口。
func copyValidationStructure(v reflect.Value, visiting map[any]reflect.Value, schemas bool) reflect.Value {
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() || !schemas && v.Type() == reflect.TypeFor[*openapi3.Schema]() || v.Type() == reflect.TypeFor[*openapi3.ExampleRef]() {
			return v
		}
		original := v.Interface()
		if previous, ok := visiting[original]; ok {
			return previous
		}
		copied := reflect.New(v.Type().Elem())
		visiting[original] = copied
		copied.Elem().Set(copyValidationStructure(v.Elem(), visiting, schemas))
		return copied
	case reflect.Struct:
		copied := reflect.New(v.Type()).Elem()
		copied.Set(v)
		for i := range v.NumField() {
			field := v.Type().Field(i)
			if field.IsExported() && field.Name != "Origin" && field.Name != "Extensions" {
				copied.Field(i).Set(copyValidationStructure(v.Field(i), visiting, schemas))
			}
		}
		return copied
	case reflect.Map:
		if v.IsNil() {
			return v
		}
		copied := reflect.MakeMapWithSize(v.Type(), v.Len())
		for it := v.MapRange(); it.Next(); {
			copied.SetMapIndex(it.Key(), copyValidationStructure(it.Value(), visiting, schemas))
		}
		return copied
	case reflect.Slice:
		if v.IsNil() {
			return v
		}
		copied := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := range v.Len() {
			copied.Index(i).Set(copyValidationStructure(v.Index(i), visiting, schemas))
		}
		return copied
	default:
		return v
	}
}
