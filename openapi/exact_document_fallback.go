package openapi

import (
	"fmt"
	"strconv"
	"strings"
)

// 未实现的方言在原库中回退到 OpenAPI 访值器。单独构造当前根真正可到达的 Schema：
// 父节点忽略的 if/$defs 等仍保有其原位置，其他默认值可独立从相应子节点开始编译。
func (p *exactDocumentPlan) fallbackWithLegacyKeywords(check exactInstanceCheck) (*exactSchemaCompiler, string, error) {
	graph := legacyFallbackGraph{plan: p, names: make(map[string]string), definitions: make(map[string]any)}
	ref, err := graph.include(check.location)
	if err != nil {
		return nil, "", err
	}
	compiler, err := newExactSchemaCompiler(map[string]any{"$defs": graph.definitions}, check.direction, true, &p.numbers)
	return compiler, exactOpenAPIDocumentURL + ref, err
}

type legacyFallbackGraph struct {
	plan        *exactDocumentPlan
	names       map[string]string
	definitions map[string]any
}

func (g *legacyFallbackGraph) include(loc wireLocation) (string, error) {
	if ref := g.names[loc.pointer]; ref != "" {
		return ref, nil
	}
	name := strconv.Itoa(len(g.names))
	ref := "#/$defs/" + name
	g.names[loc.pointer] = ref
	value := cloneSchemaWire(loc.value)
	if err := g.project(value); err != nil {
		return "", err
	}
	g.definitions[name] = value
	return ref, nil
}

func (g *legacyFallbackGraph) reference(ref string) (string, error) {
	target, err := g.plan.dereference(wireLocation{value: map[string]any{"$ref": ref}})
	if err != nil {
		return "", err
	}
	if target.value == nil {
		return "", fmt.Errorf("找不到引用的 Schema：%s", ref)
	}
	return g.include(target)
}

func (g *legacyFallbackGraph) project(value any) error {
	schema := schemaObject(value)
	if schema == nil {
		return nil
	}
	if ref, ok := schema["$ref"].(string); ok {
		target, err := g.reference(ref)
		if err != nil {
			return err
		}
		schema["$ref"] = target
	}
	// 旧访值器按前缀长度决定 items 的起点，但不对该前缀执行 2020-12 的断言。
	if prefix, ok := schema["prefixItems"].([]any); ok {
		for i := range prefix {
			prefix[i] = true
		}
	}
	for _, key := range []string{
		"$id", "$schema", "$anchor", "$dynamicRef", "$dynamicAnchor", "$defs", "const",
		"if", "then", "else", "contains", "minContains", "maxContains", "patternProperties",
		"dependentSchemas", "dependentRequired", "propertyNames", "unevaluatedItems", "unevaluatedProperties", "contentSchema",
	} {
		delete(schema, key)
	}
	if mapping := schemaObject(schemaObject(schema["discriminator"])["mapping"]); mapping != nil {
		for name, value := range mapping {
			ref, ok := value.(string)
			if !ok || ref == "" {
				continue
			}
			if !strings.Contains(ref, "/") {
				ref = "#/components/schemas/" + ref
			}
			if target, err := g.reference(ref); err == nil {
				mapping[name] = target
			}
		}
	}
	var err error
	visitSchemaChildren(schema, func(child any) {
		if err == nil {
			err = g.project(child)
		}
	})
	return err
}
