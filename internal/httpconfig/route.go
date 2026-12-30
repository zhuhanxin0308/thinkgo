package httpconfig

import (
	"fmt"
	"sort"
	"strings"

	"github.com/zhuhanxin0308/thinkgo/v3/route"
)

// ApplyRoutes 将 route.json 的全部字段应用到路由器。
func ApplyRoutes(routeConfig map[string]any, router *route.Router, report func(error)) {
	if len(routeConfig) == 0 || router == nil {
		return
	}

	allowed := map[string]struct{}{
		"pathinfo_depr":         {},
		"url_lazy_route":        {},
		"url_route_must":        {},
		"url_case_sensitive":    {},
		"route_auto_group":      {},
		"route_rule_merge":      {},
		"route_complete_match":  {},
		"default_route_pattern": {},
		"default_controller":    {},
		"default_action":        {},
		"default_module":        {},
		"empty_controller":      {},
		"controller_layer":      {},
		"url_html_suffix":       {},
		"remove_slash":          {},
		"controller_suffix":     {},
		"action_suffix":         {},
		"action_bind_param":     {},
		"url_common_param":      {},
		"request_cache_key":     {},
		"request_cache_expire":  {},
		"request_cache_except":  {},
		"request_cache_tag":     {},
		"api_version":           {},
	}
	keys := make([]string, 0, len(routeConfig))
	for key := range routeConfig {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if _, exists := allowed[key]; !exists {
			report(fmt.Errorf("route 配置包含未知字段 %q", key))
		}
	}

	caseSensitive, err := readRouteBool(routeConfig, "url_case_sensitive", false)
	if err != nil {
		report(err)
	} else if err := router.SetCaseSensitive(caseSensitive); err != nil {
		report(fmt.Errorf("设置 URL 大小写规则失败: %w", err))
	}
	completeMatch, err := readRouteBool(routeConfig, "route_complete_match", false)
	if err != nil {
		report(err)
	} else if err := router.SetCompleteMatch(completeMatch); err != nil {
		report(fmt.Errorf("设置路由完整匹配规则失败: %w", err))
	}
	removeSlash, err := readRouteBool(routeConfig, "remove_slash", false)
	if err != nil {
		report(err)
	} else if err := router.SetRemoveSlash(removeSlash); err != nil {
		report(fmt.Errorf("设置路由末尾斜杠规则失败: %w", err))
	}
	if _, err := readRouteBool(routeConfig, "controller_suffix", false); err != nil {
		report(err)
	}
	if raw, exists := routeConfig["action_suffix"]; exists {
		if _, ok := raw.(string); !ok {
			report(fmt.Errorf("route.action_suffix 必须是字符串"))
		}
	}
	if raw, exists := routeConfig["action_bind_param"]; exists {
		mode, ok := raw.(string)
		if !ok {
			report(fmt.Errorf("route.action_bind_param 必须是字符串"))
		} else {
			switch strings.ToLower(strings.TrimSpace(mode)) {
			case "route", "get", "param":
			default:
				report(fmt.Errorf("route.action_bind_param 必须是 route、get 或 param"))
			}
		}
	}

	if raw, exists := routeConfig["url_html_suffix"]; exists {
		extension, ok := raw.(string)
		if !ok {
			report(fmt.Errorf("route.url_html_suffix 必须是字符串"))
		} else if err := router.SetDefaultExtension(extension); err != nil {
			report(fmt.Errorf("设置 URL 后缀失败: %w", err))
		}
	}
	if raw, exists := routeConfig["default_route_pattern"]; exists {
		pattern, ok := raw.(string)
		if !ok {
			report(fmt.Errorf("route.default_route_pattern 必须是字符串"))
		} else if err := router.SetDefaultPattern(pattern); err != nil {
			report(fmt.Errorf("设置默认路由变量规则失败: %w", err))
		}
	}
	if raw, exists := routeConfig["controller_layer"]; exists {
		layer, ok := raw.(string)
		if !ok {
			report(fmt.Errorf("route.controller_layer 必须是字符串"))
		} else if err := router.SetControllerLayer(layer); err != nil {
			report(fmt.Errorf("设置控制器层失败: %w", err))
		}
	}
	if raw, exists := routeConfig["default_controller"]; exists {
		controller, ok := raw.(string)
		if !ok || strings.TrimSpace(controller) == "" {
			report(fmt.Errorf("route.default_controller 必须是非空字符串"))
		} else if err := router.SetDefaultController(controller); err != nil {
			report(fmt.Errorf("设置默认路由控制器失败: %w", err))
		}
	}
	if raw, exists := routeConfig["default_action"]; exists {
		action, ok := raw.(string)
		if !ok || strings.TrimSpace(action) == "" {
			report(fmt.Errorf("route.default_action 必须是非空字符串"))
		} else if err := router.SetDefaultAction(action); err != nil {
			report(fmt.Errorf("设置默认路由动作失败: %w", err))
		}
	}
	// 缺省配置与 NewRouter 保持一致：未声明规则的请求不自动调用控制器。
	mustRoute, err := readRouteBool(routeConfig, "url_route_must", true)
	if err != nil {
		report(err)
	} else if err := router.EnableAutoRoute(!mustRoute); err != nil {
		report(fmt.Errorf("设置自动路由开关失败: %w", err))
	}
}

// readRouteBool 读取路由布尔字段，兼容 ThinkPHP 常见的 true、false、1 和 0 写法。
func readRouteBool(values map[string]interface{}, name string, defaultValue bool) (bool, error) {
	raw, exists := values[name]
	if !exists {
		return defaultValue, nil
	}
	switch value := raw.(type) {
	case bool:
		return value, nil
	case string:
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "true", "1":
			return true, nil
		case "false", "0":
			return false, nil
		}
	}
	return defaultValue, fmt.Errorf("route.%s 必须是布尔值", name)
}
