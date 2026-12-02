package openapi

import (
	"regexp"
	"strconv"
	"strings"
)

// 只选择可能比较当前样本计数的 Schema。组合分支和动态作用域由已有校验器裁决，
// 预筛本身不验证样本，也不执行任何格式回调。
func (p *exactDocumentPlan) hasApplicableCount(root wireLocation, value any) bool {
	type referenceVisit struct{ ref, sample string }
	seen := make(map[referenceVisit]bool)
	var visit func(map[string]any, wireLocation) bool
	visit = func(schema map[string]any, sample wireLocation) bool {
		if schema == nil {
			return false
		}
		child := func(key string) bool { return visit(schemaObject(schema[key]), sample) }
		switch v := sample.value.(type) {
		case string:
			if needsExactCount(schema["minLength"]) || needsExactCount(schema["maxLength"]) {
				return true
			}
		case []any:
			if needsExactCount(schema["minItems"]) || needsExactCount(schema["maxItems"]) ||
				schema["contains"] != nil && (needsExactCount(schema["minContains"]) || needsExactCount(schema["maxContains"])) {
				return true
			}
			prefix, _ := schema["prefixItems"].([]any)
			items := schema["items"]
			if tuple, ok := items.([]any); ok {
				prefix, items = tuple, schema["additionalItems"]
			}
			for i := range v {
				at := sample.child(strconv.Itoa(i))
				// 旧方言忽略 prefixItems。预筛覆盖两种有效路径，实际方言只验证一次。
				if i < len(prefix) && visit(schemaObject(prefix[i]), at) || visit(schemaObject(items), at) ||
					visit(schemaObject(schema["contains"]), at) || visit(schemaObject(schema["unevaluatedItems"]), at) {
					return true
				}
			}
		case map[string]any:
			if needsExactCount(schema["minProperties"]) || needsExactCount(schema["maxProperties"]) {
				return true
			}
			for key := range v {
				at := sample.child(key)
				if visit(schemaObject(schema["propertyNames"]), wireLocation{value: key, pointer: at.pointer + "/~name"}) ||
					visit(schemaObject(schemaObject(schema["dependentSchemas"])[key]), sample) ||
					visit(schemaObject(schemaObject(schema["dependencies"])[key]), sample) {
					return true
				}
				property := schemaObject(schema["properties"])[key]
				if visit(schemaObject(property), at) {
					return true
				}
				matched := property != nil
				for pattern, rule := range schemaObject(schema["patternProperties"]) {
					matches, err := regexp.MatchString(pattern, key)
					if matches || err != nil {
						matched = matched || matches
						if visit(schemaObject(rule), at) {
							return true
						}
					}
				}
				// 浮点投影可能让原生编译意外回退。对没有显式声明的键同时考虑附加属性，
				// 最终是否适用交给原始 Schema 的方言，预筛不运行格式回调。
				if property == nil && visit(schemaObject(schema["additionalProperties"]), at) ||
					!matched && visit(schemaObject(schema["unevaluatedProperties"]), at) {
					return true
				}
			}
		default:
			return false
		}
		if ref, ok := schema["$ref"].(string); ok && strings.HasPrefix(ref, "#/components/") {
			key := referenceVisit{ref, sample.pointer}
			if !seen[key] {
				seen[key] = true
				target, err := p.dereference(wireLocation{value: schema})
				if err == nil && visit(schemaObject(target.value), sample) {
					return true
				}
			}
		}
		ref, _ := schema["$ref"].(string)
		if ref != "" && !strings.HasPrefix(ref, "#/components/") || schema["$dynamicRef"] != nil || schema["$recursiveRef"] != nil {
			// 由已有编译器解析资源指针及动态锚；未被引用的扩展和定义不会进入编译队列。
			compiled, err := p.compile(exactInstanceCheck{location: root}, false)
			if err == nil {
				return compiled.hasCount
			}
			// 不支持的方言或资源仍走原有回退判断；这里不报告先于实际样本位置的错误。
			return p.anySchema(schemaObject(root.value), make(map[string]bool), func(s map[string]any) bool {
				for key, count := range s {
					if schemaCountFields[key] != nil && needsExactCount(count) {
						return true
					}
				}
				return false
			})
		}
		if child("not") || schema["if"] != nil && (child("if") || child("then") || child("else")) {
			return true
		}
		for _, key := range []string{"allOf", "anyOf", "oneOf"} {
			choices, _ := schema[key].([]any)
			for _, choice := range choices {
				if visit(schemaObject(choice), sample) {
					return true
				}
			}
		}
		return false
	}
	return visit(schemaObject(root.value), wireLocation{value: value})
}
