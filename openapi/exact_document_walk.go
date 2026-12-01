package openapi

import (
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
)

// wireLocation 指向来源文档中的一个物理位置。即使结构解码已将引用解析为共享指针，
// 也从对应 JSON Pointer 读取十进制原文，示例中的业务键不会被误作 Schema 关键字。
type wireLocation struct {
	value   any
	pointer string
}

func (loc wireLocation) child(key string) wireLocation {
	var value any
	switch v := loc.value.(type) {
	case map[string]any:
		value = v[key]
	case []any:
		if i, err := strconv.Atoi(key); err == nil && i >= 0 && i < len(v) {
			value = v[i]
		}
	}
	escaped := strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1")
	return wireLocation{value, loc.pointer + "/" + escaped}
}

// atPointer 接受已经 URI 解码的 RFC 6901 指针，避免引用中的转义字段名被重复解码。
func (loc wireLocation) atPointer(pointer string) wireLocation {
	if pointer == "" {
		return loc
	}
	for token := range strings.SplitSeq(pointer[1:], "/") {
		key := strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
		loc = loc.child(key)
	}
	return loc
}

func (p *exactDocumentPlan) dereference(loc wireLocation) (wireLocation, error) {
	var seen map[string]bool
	for {
		ref, _ := schemaObject(loc.value)["$ref"].(string)
		if ref == "" {
			return loc, nil
		}
		uri, err := url.Parse(ref)
		if err != nil || !strings.HasPrefix(ref, "#") || !strings.HasPrefix(uri.Fragment, "/") {
			return loc, fmt.Errorf("无法解析文档内引用 %q", ref)
		}
		if seen == nil {
			seen = make(map[string]bool)
		}
		if seen[ref] {
			return loc, fmt.Errorf("循环引用没有实体：%s", ref)
		}
		seen[ref] = true
		loc = (wireLocation{value: p.source}).atPointer(uri.Fragment)
	}
}

type exactDocumentVisit struct {
	object    any
	direction string
}

func (p *exactDocumentPlan) collect(document *openapi3.T) error {
	return p.walk(reflect.ValueOf(document), wireLocation{value: p.source}, "")
}

// 只遍历库的结构化字段，接口值中的示例、扩展与用户 JSON 保留为原数据。
func (p *exactDocumentPlan) walk(v reflect.Value, loc wireLocation, direction string) error {
	if !v.IsValid() || loc.value == nil {
		return nil
	}
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return nil
		}
		obj := v.Interface()
		switch obj.(type) {
		case *openapi3.RequestBody:
			direction = "request"
		case *openapi3.Response:
			direction = "response"
		}
		visit := exactDocumentVisit{obj, direction}
		if p.seen[visit] {
			return nil
		}
		p.seen[visit] = true
		return p.walkObject(obj, v, loc, direction)
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[openapi3.BoolSchema]() {
			return p.walk(v.FieldByName("Schema"), loc, direction)
		}
		for i := 0; i < v.NumField(); i++ {
			field := v.Type().Field(i)
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if field.PkgPath != "" || name == "" || name == "-" {
				continue
			}
			if err := p.walk(v.Field(i), loc.child(name), direction); err != nil {
				return err
			}
		}
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String {
			return nil
		}
		for _, key := range slices.Sorted(maps.Keys(schemaObject(loc.value))) {
			entry := v.MapIndex(reflect.ValueOf(key).Convert(v.Type().Key()))
			if err := p.walk(entry, loc.child(key), direction); err != nil {
				return err
			}
		}
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			if err := p.walk(v.Index(i), loc.child(strconv.Itoa(i)), direction); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *exactDocumentPlan) walkObject(obj any, v reflect.Value, loc wireLocation, direction string) error {
	switch node := obj.(type) {
	case *openapi3.Paths:
		return p.walk(reflect.ValueOf(node.Map()), loc, direction)
	case *openapi3.Responses:
		return p.walk(reflect.ValueOf(node.Map()), loc, direction)
	case *openapi3.Callback:
		return p.walk(reflect.ValueOf(node.Map()), loc, direction)
	case *openapi3.PathItem:
		var err error
		loc, err = p.dereference(loc)
		if err != nil {
			return err
		}
	case *openapi3.Schema:
		if node.SchemaDialect != "" || node.SchemaID != "" {
			p.resources = append(p.resources, loc.pointer)
		}
		for _, name := range []string{"default", "example"} {
			value := loc.child(name)
			if value.value != nil && p.needsExactInstance(node, loc, value.value) {
				p.checks = append(p.checks, exactInstanceCheck{schema: node, location: loc, value: value.value, name: value.pointer, direction: direction})
				switch name {
				case "default":
					p.clearSamples = append(p.clearSamples, func() { node.Default = nil })
				case "example":
					p.clearSamples = append(p.clearSamples, func() { node.Example = nil })
				}
			}
		}
	case *openapi3.Header:
		// Header 有独立 Validate，只通过 schema 或 content 检查，未委托 Parameter.Validate。
		if err := p.walk(reflect.ValueOf(node.Schema), loc.child("schema"), direction); err != nil {
			return err
		}
		return p.walk(reflect.ValueOf(node.Content), loc.child("content"), direction)
	case *openapi3.MediaType:
		// 媒体本身的示例有方向，Schema 注解和其所有子 Schema 均为中立。
		if err := p.holder(&node.Schema, node.Example, node.Examples, loc, direction); err != nil {
			return err
		}
		if err := p.walk(reflect.ValueOf(node.Schema), loc.child("schema"), ""); err != nil {
			return err
		}
		if err := p.walk(reflect.ValueOf(node.ItemSchema), loc.child("itemSchema"), ""); err != nil {
			return err
		}
		return p.walk(reflect.ValueOf(node.Encoding), loc.child("encoding"), direction)
	case *openapi3.Parameter:
		if err := p.holder(&node.Schema, node.Example, node.Examples, loc, direction); err != nil {
			return err
		}
	case *openapi3.ExampleRef:
		return nil
	}
	elem := v.Elem()
	if strings.HasSuffix(elem.Type().Name(), "Ref") && elem.Kind() == reflect.Struct {
		target := elem.FieldByName("Value")
		if target.IsValid() {
			resolved, err := p.dereference(loc)
			if err != nil {
				return err
			}
			return p.walk(target, resolved, direction)
		}
	}
	return p.walk(elem, loc, direction)
}

func (p *exactDocumentPlan) holder(field **openapi3.SchemaRef, example any, examples openapi3.Examples, loc wireLocation, direction string) error {
	schema := *field
	if schema == nil || schema.Value == nil || (example == nil && len(examples) == 0) {
		return nil
	}
	target, err := p.dereference(loc.child("schema"))
	if err != nil {
		return err
	}
	var checks []exactInstanceCheck
	var anyExact bool
	add := func(source wireLocation, nativeValue any) {
		check := exactInstanceCheck{schema: schema.Value, location: target, value: source.value, name: source.pointer, direction: direction}
		if p.needsExactInstance(schema.Value, target, source.value) {
			anyExact = true
		} else {
			check.native, check.value = true, nativeValue
		}
		checks = append(checks, check)
	}
	if example != nil {
		add(loc.child("example"), example)
	}
	for _, name := range slices.Sorted(maps.Keys(examples)) {
		record, err := p.dereference(loc.child("examples").child(name))
		if err != nil {
			return err
		}
		if ref := examples[name]; ref != nil && ref.Value != nil {
			add(record.child("value"), ref.Value.Value)
		}
	}
	if !anyExact {
		return nil
	}
	p.checks = append(p.checks, checks...)
	// 原成员仍由 kin 检查 example/examples 互斥、命名示例的值/链接/扩展和引用。
	// 只把实例断言移交给精确校验；原 Schema 随后独立完成结构检查。
	p.detachedSchemas = append(p.detachedSchemas, schema)
	p.clearSamples = append(p.clearSamples, func() { *field = openapi3.NewSchemaRef("", openapi3.NewSchema()) })
	return nil
}
