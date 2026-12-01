package openapi

import (
	"errors"
	"fmt"
	"maps"
	"math"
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
	if p.group == nil {
		switch owner := v.Interface().(type) {
		case openapi3.Parameters, *openapi3.SchemaRef, *openapi3.ParameterRef, *openapi3.RequestBodyRef, *openapi3.ResponseRef, *openapi3.HeaderRef:
			group := &exactSampleGroup{owner: owner.(exactGroupOwner), path: p.path}
			p.group = group
			defer func() {
				if len(group.checks) != 0 {
					p.groups = append(p.groups, group)
				}
				p.group = nil
			}()
		}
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
		defer delete(p.seen, visit)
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

type exactDocumentField struct {
	name  string
	value any
}

func (p *exactDocumentPlan) walkFields(loc wireLocation, direction string, fields ...exactDocumentField) error {
	for _, field := range fields {
		if err := p.walk(reflect.ValueOf(field.value), loc.child(field.name), direction); err != nil {
			return err
		}
	}
	return nil
}

func (p *exactDocumentPlan) walkObject(obj any, v reflect.Value, loc wireLocation, direction string) error {
	switch node := obj.(type) {
	case *openapi3.Components:
		return p.walkFields(loc, direction,
			exactDocumentField{"schemas", node.Schemas}, exactDocumentField{"parameters", node.Parameters},
			exactDocumentField{"requestBodies", node.RequestBodies}, exactDocumentField{"responses", node.Responses},
			exactDocumentField{"headers", node.Headers}, exactDocumentField{"callbacks", node.Callbacks})
	case *openapi3.Paths:
		for _, path := range node.Keys() {
			p.path = path
			if err := p.walk(reflect.ValueOf(node.Value(path)), loc.child(path), direction); err != nil {
				return err
			}
		}
		p.path = ""
		return nil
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
		operations := node.Operations()
		for _, method := range slices.Sorted(maps.Keys(operations)) {
			at := loc.child(strings.ToLower(method))
			if at.value == nil {
				at = loc.child("additionalOperations").child(method)
			}
			if err := p.walk(reflect.ValueOf(operations[method]), at, direction); err != nil {
				return err
			}
		}
		return p.walk(reflect.ValueOf(node.Parameters), loc.child("parameters"), direction)
	case *openapi3.Operation:
		return p.walkFields(loc, direction, exactDocumentField{"parameters", node.Parameters},
			exactDocumentField{"requestBody", node.RequestBody}, exactDocumentField{"responses", node.Responses})
	case *openapi3.Response:
		return p.walkFields(loc, direction, exactDocumentField{"content", node.Content}, exactDocumentField{"headers", node.Headers})
	case *openapi3.Schema:
		return p.walkSchema(node, loc, direction)
	case *openapi3.SchemaRef:
		if p.schemaRoot == nil {
			p.schemaRoot = node
			defer func() { p.schemaRoot = nil }()
		}
	case *openapi3.Header:
		// Header 有独立 Validate，只通过 schema 或 content 检查，未委托 Parameter.Validate。
		if err := p.walk(reflect.ValueOf(node.Schema), loc.child("schema"), direction); err != nil {
			return err
		}
		return p.walk(reflect.ValueOf(node.Content), loc.child("content"), direction)
	case *openapi3.MediaType:
		// 媒体本身的示例有方向，Schema 注解和其所有子 Schema 均为中立。
		if err := p.walk(reflect.ValueOf(node.Schema), loc.child("schema"), ""); err != nil {
			return err
		}
		if err := p.holder(node.Schema, &node.Example, &node.Examples, &node.Origin, loc, direction); err != nil {
			return err
		}
		if err := p.walk(reflect.ValueOf(node.Encoding), loc.child("encoding"), direction); err != nil {
			return err
		}
		return p.walk(reflect.ValueOf(node.ItemSchema), loc.child("itemSchema"), "")
	case *openapi3.Parameter:
		if err := p.walkFields(loc, direction, exactDocumentField{"content", node.Content}, exactDocumentField{"schema", node.Schema}); err != nil {
			return err
		}
		return p.holder(node.Schema, &node.Example, &node.Examples, &node.Origin, loc, direction)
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
			if _, schema := obj.(*openapi3.SchemaRef); !schema && elem.FieldByName("Ref").String() != "" {
				visit := exactDocumentVisit{resolved.pointer, direction}
				if p.seen[visit] {
					return nil
				}
				p.seen[visit] = true
				defer delete(p.seen, visit)
				// 独立使用同一参数或响应时，不共享持有样本的外壳；内部 Schema 仍按引用去重。
				target.Set(copyValidationStructure(target, make(map[any]reflect.Value), false))
			}
			return p.walk(target, resolved, direction)
		}
	}
	return p.walk(elem, loc, direction)
}

func (p *exactDocumentPlan) walkSchema(node *openapi3.Schema, loc wireLocation, direction string) error {
	// 每次独立调用 Schema.Validate 都重新访问共享引用，单次调用只访问每个实体一次。
	if p.schemaSeen == nil {
		p.schemaSeen = make(map[*openapi3.Schema]bool)
		defer func() { p.schemaSeen = nil }()
	}
	if p.schemaSeen[node] {
		return nil
	}
	p.schemaSeen[node] = true
	if node.SchemaDialect != "" || node.SchemaID != "" {
		p.resources = append(p.resources, loc.pointer)
	}
	if err := p.walkFields(loc, direction,
		exactDocumentField{"oneOf", node.OneOf}, exactDocumentField{"anyOf", node.AnyOf}, exactDocumentField{"allOf", node.AllOf},
		exactDocumentField{"not", node.Not}, exactDocumentField{"if", node.If}, exactDocumentField{"then", node.Then},
		exactDocumentField{"else", node.Else}, exactDocumentField{"items", node.Items}, exactDocumentField{"properties", node.Properties},
		exactDocumentField{"additionalProperties", node.AdditionalProperties.Schema}, exactDocumentField{"prefixItems", node.PrefixItems},
		exactDocumentField{"contains", node.Contains}, exactDocumentField{"patternProperties", node.PatternProperties},
		exactDocumentField{"dependentSchemas", node.DependentSchemas}, exactDocumentField{"$defs", node.Defs},
		exactDocumentField{"propertyNames", node.PropertyNames}, exactDocumentField{"unevaluatedItems", node.UnevaluatedItems.Schema},
		exactDocumentField{"unevaluatedProperties", node.UnevaluatedProperties.Schema}, exactDocumentField{"contentSchema", node.ContentSchema}); err != nil {
		return err
	}
	for _, sample := range []struct {
		name  string
		field *any
	}{{"default", &node.Default}, {"example", &node.Example}} {
		original := *sample.field
		if original == nil {
			continue
		}
		root := p.schemaRoot
		site := exactSampleSite{}
		site.reachable = func(validate func() error) bool {
			// 同一个实体可由成员内多个独立 Schema 入口先后使用。先确定这次调用确实发生。
			saved := root.Value
			root.Value = openapi3.NewSchema().WithDefault(math.NaN())
			entered := errors.Is(validate(), openapi3.ErrSchemaInputNaN)
			root.Value = saved
			if !entered {
				return false
			}
			// 输入只能是 JSON 数字，故 NaN 哨兵只可能来自这个私有校验位置。
			*sample.field = math.NaN()
			defer func() { *sample.field = nil }()
			return errors.Is(root.Validate(p.ctx, openapi3.IsOpenAPI31OrLater()), openapi3.ErrSchemaInputNaN)
		}
		site.report = func(reports map[*openapi3.Origin]error, err error) {
			// 只分离此调用入口的 Schema 图，其他独立根仍看见原定义，同根共享与循环沿用同一副本。
			clones := make(map[any]reflect.Value)
			root.Value = copyValidationStructure(reflect.ValueOf(root.Value), clones, true).Interface().(*openapi3.Schema)
			failed := clones[node].Interface().(*openapi3.Schema)
			failed.Origin = new(openapi3.Origin)
			reports[failed.Origin] = err
			if sample.name == "default" {
				failed.Default = math.NaN()
			} else {
				failed.Example = math.NaN()
			}
		}
		p.addCheck(node, loc, loc.child(sample.name), original, direction, nil, site)
		p.muteSamples = append(p.muteSamples, func(mute bool) {
			if mute {
				*sample.field = nil
			} else {
				*sample.field = original
			}
		})
	}
	return nil
}

func (p *exactDocumentPlan) addCheck(schema *openapi3.Schema, target, source wireLocation, native any, direction string, example *openapi3.ExampleRef, site exactSampleSite) {
	check := exactInstanceCheck{schema: schema, location: target, value: source.value, name: source.pointer, direction: direction, example: example, exactSampleSite: site}
	if p.needsExactInstance(schema, target, source.value) {
		p.precise = true
	} else {
		check.native, check.value = true, native
	}
	p.group.checks = append(p.group.checks, check)
}

func (p *exactDocumentPlan) holder(schema *openapi3.SchemaRef, single *any, named *openapi3.Examples, origin **openapi3.Origin, loc wireLocation, direction string) error {
	example, examples := *single, *named
	if schema == nil || schema.Value == nil || (example == nil && len(examples) == 0) || (example != nil && examples != nil) {
		return nil
	}
	target, err := p.dereference(loc.child("schema"))
	if err != nil {
		return err
	}
	reachable := func(validate func() error) bool {
		// 原库先查 Schema，再查示例互斥。用私有位置区分同一成员中其他媒体或参数的错误。
		mark, saved := new(openapi3.Origin), *origin
		*origin, *single, *named = mark, true, openapi3.Examples{}
		defer func() { *origin, *single, *named = saved, nil, nil }()
		e, ok := errors.AsType[*openapi3.MutuallyExclusiveFieldsError](validate())
		return ok && e.Origin == mark
	}
	site := func(name string, ref *openapi3.ExampleRef) exactSampleSite {
		return exactSampleSite{reachable: reachable, report: func(reports map[*openapi3.Origin]error, cause error) {
			// 命名示例先校验引用及元数据。原生错误直接由文档库从实际成员位置报告。
			if ref != nil && ref.Validate(p.ctx, openapi3.IsOpenAPI31OrLater()) != nil {
				*named = openapi3.Examples{name: ref}
				return
			}
			mark := new(openapi3.Origin)
			reports[mark] = cause
			*origin = mark
			schema.Value = openapi3.NewBoolSchema()
			if ref == nil {
				*single = ""
			} else {
				*named = openapi3.Examples{name: {Value: &openapi3.Example{Value: ""}}}
			}
		}}
	}
	if example != nil {
		p.addCheck(schema.Value, target, loc.child("example"), example, direction, nil, site("", nil))
	}
	for _, name := range slices.Sorted(maps.Keys(examples)) {
		record, err := p.dereference(loc.child("examples").child(name))
		if err != nil {
			return err
		}
		if ref := examples[name]; ref != nil && ref.Value != nil {
			p.addCheck(schema.Value, target, record.child("value"), ref.Value.Value, direction, ref, site(name, ref))
		}
	}
	p.muteSamples = append(p.muteSamples, func(mute bool) {
		if mute {
			*single, *named = nil, nil
		} else {
			*single, *named = example, examples
		}
	})
	return nil
}
