package httpconfig

import (
	"fmt"
	"sort"
	"strings"

	"github.com/zhuhanxin0308/thinkgo/v3/middleware"
)

// ApplyMiddleware 将 middleware.json 的 alias 和 priority 接入全局管道。
// Go 中间件不能从 JSON 反射构造，因此 alias 的值定义为已注册别名，并支持别名链。
func ApplyMiddleware(values map[string]any, pipeline *middleware.Pipeline, onError func(error)) {
	if len(values) == 0 || pipeline == nil {
		return
	}
	valid := true
	report := func(err error) {
		valid = false
		onError(err)
	}
	for key := range values {
		if key != "alias" && key != "priority" {
			report(fmt.Errorf("middleware 配置包含未知字段 %q", key))
		}
	}

	var handlers map[string]middleware.Handler
	if rawAliases, exists := values["alias"]; exists {
		aliases, ok := rawAliases.(map[string]interface{})
		if !ok {
			report(fmt.Errorf("middleware.alias 必须是对象"))
		} else {
			handlers = resolveAliases(pipeline, aliases, report)
		}
	}
	var names []string
	rawPriority, hasPriority := values["priority"]
	if hasPriority {
		var priority []interface{}
		ok := true
		switch typed := rawPriority.(type) {
		case []interface{}:
			priority = typed
		case []string:
			priority = make([]interface{}, len(typed))
			for index, name := range typed {
				priority[index] = name
			}
		default:
			ok = false
		}
		if !ok {
			report(fmt.Errorf("middleware.priority 必须是字符串数组"))
			return
		}
		names = make([]string, 0, len(priority))
		seen := make(map[string]struct{}, len(priority))
		for index, rawName := range priority {
			name, ok := rawName.(string)
			name = strings.TrimSpace(name)
			if !ok || name == "" {
				report(fmt.Errorf("middleware.priority[%d] 必须是非空字符串", index))
				continue
			}
			if _, exists := seen[name]; exists {
				report(fmt.Errorf("middleware.priority 包含重复别名 %q", name))
				continue
			}
			if handlers[name] == nil && pipeline.ResolveAlias(name) == nil {
				report(fmt.Errorf("middleware.priority 引用了未注册别名 %q", name))
				continue
			}
			seen[name] = struct{}{}
			names = append(names, name)
		}
	}
	// 别名和优先级属于同一份配置，任一校验失败时保留原管道。
	if !valid {
		return
	}
	for name, handler := range handlers {
		pipeline.Alias(name, handler)
	}
	if hasPriority {
		pipeline.SetPriority(names)
	}
}

func resolveAliases(pipeline *middleware.Pipeline, values map[string]any, report func(error)) map[string]middleware.Handler {
	targets := make(map[string]string, len(values))
	rawKeys := make([]string, 0, len(values))
	for key := range values {
		rawKeys = append(rawKeys, key)
	}
	sort.Strings(rawKeys)
	originalNames := make(map[string]string, len(values))
	for _, original := range rawKeys {
		alias := strings.TrimSpace(original)
		if previous, exists := originalNames[alias]; exists {
			// 发布前拒绝歧义；相同目标也不允许多个原始键争用一个别名。
			report(fmt.Errorf("middleware.alias 包含规范化后重复别名 %q（原始键 %q 与 %q）", alias, previous, original))
			return nil
		}
		originalNames[alias] = original
		rawTarget := values[original]
		target, ok := rawTarget.(string)
		if !ok {
			report(fmt.Errorf("middleware.alias[%q] 必须是已注册别名字符串", alias))
			continue
		}
		target = strings.TrimSpace(target)
		if alias == "" || target == "" {
			report(fmt.Errorf("middleware.alias 包含空别名或空目标"))
			continue
		}
		if strings.ContainsAny(alias, "\r\n\x00") || strings.ContainsAny(target, "\r\n\x00") {
			report(fmt.Errorf("middleware.alias %q 包含控制字符", alias))
			continue
		}
		targets[alias] = target
	}

	// 优先沿本批定义查找，只有链尾才读取已有处理器。用迭代遍历避免深链递归。
	resolved := make(map[string]middleware.Handler, len(targets))
	var chain []string
	for _, key := range rawKeys {
		alias := strings.TrimSpace(key)
		if _, done := resolved[alias]; done {
			continue
		}
		chain = chain[:0]
		name := alias
		var handler middleware.Handler
		for {
			target, defined := targets[name]
			if !defined {
				handler = pipeline.ResolveAlias(name)
				break
			}
			if cached, seen := resolved[name]; seen {
				handler = cached
				break
			}
			// 当前链尚未解析完，重复遇到同一名称说明存在环。
			resolved[name] = nil
			chain = append(chain, name)
			name = target
		}
		for _, member := range chain {
			resolved[member] = handler
			if handler == nil {
				report(fmt.Errorf("middleware.alias %q 的目标 %q 未注册或存在循环引用", member, targets[member]))
			}
		}
	}
	return resolved
}
