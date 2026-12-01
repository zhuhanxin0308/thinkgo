package openapi

import (
	"errors"
	"reflect"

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
