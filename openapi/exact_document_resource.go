package openapi

import (
	"fmt"
	"strconv"
	"strings"
)

// 实例校验接收当前 Schema 本身。只把其中可到达的 OpenAPI 组件引用搬到该资源，
// JSON Schema 自己的 $id、片段指针和动态锚均由标准编译器在原有层次中解析。
func (p *exactDocumentPlan) instanceSchemaResource(source any) (any, error) {
	if !hasInternalSchemaRef(source) {
		return source, nil
	}
	resource := cloneSchemaWire(source)
	names := make(map[string]string)
	definitions := make(map[string]any)
	var collect func(any) error
	collect = func(value any) error {
		schema := schemaObject(value)
		if ref, ok := schema["$ref"].(string); ok && strings.HasPrefix(ref, "#/components/schemas/") {
			if _, seen := names[ref]; !seen {
				target, err := p.dereference(wireLocation{value: schema})
				if err != nil {
					return err
				}
				if target.value == nil {
					return fmt.Errorf("找不到引用的 Schema：%s", ref)
				}
				// 先给目标分配位置，递归和共享引用均复用同一份组件。
				name := "ref" + strconv.Itoa(len(names))
				names[ref] = name
				definitions[name] = cloneSchemaWire(target.value)
				if err := collect(definitions[name]); err != nil {
					return err
				}
			}
		}
		var err error
		visitSchemaChildren(schema, func(child any) {
			if err == nil {
				err = collect(child)
			}
		})
		return err
	}
	if err := collect(resource); err != nil {
		return nil, err
	}
	if len(definitions) != 0 {
		// kin 在出现已解析组件时以组件定义替换根 $defs。子资源中的引用仍相对于其自己的 $id。
		schemaObject(resource)["$defs"] = definitions
		rewriteImportedReferences(resource, names)
	}
	return resource, nil
}

// kin 也在私有编译副本的 const、enum 等 JSON 字面值中替换匹配的引用。
// 只有上一步从真实 Schema 导入的组件才有别名，扫描字面值不会加载任何目标。
func rewriteImportedReferences(value any, names map[string]string) {
	switch value := value.(type) {
	case map[string]any:
		if ref, ok := value["$ref"].(string); ok {
			if name, exists := names[ref]; exists {
				value["$ref"] = "#/$defs/" + name
			}
		}
		for _, child := range value {
			rewriteImportedReferences(child, names)
		}
	case []any:
		for _, child := range value {
			rewriteImportedReferences(child, names)
		}
	}
}

// 校验器按去掉片段后的地址加载方言，只在 Schema 位置检查声明，业务值中的同名键不参与。
func declaresSchemaDialect(value any, address string) bool {
	schema := schemaObject(value)
	if declared, ok := schema["$schema"].(string); ok {
		if base, _, _ := strings.Cut(declared, "#"); base == address {
			return true
		}
	}
	var found bool
	visitSchemaChildren(schema, func(child any) {
		if !found {
			found = declaresSchemaDialect(child, address)
		}
	})
	return found
}

// 仅复制已由 UseNumber 解码的 JSON 树。数字原文和业务示例原样保留，编译副本可独立改写。
func cloneSchemaWire(value any) any {
	switch value := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(value))
		for key, child := range value {
			out[key] = cloneSchemaWire(child)
		}
		return out
	case []any:
		out := make([]any, len(value))
		for i, child := range value {
			out[i] = cloneSchemaWire(child)
		}
		return out
	default:
		return value
	}
}
