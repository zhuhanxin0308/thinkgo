package http

import "reflect"

// controllerTarget 仅保存处理器字面量决定的名称；配置后缀和控制器实例仍按当前请求解析。
type controllerTarget struct {
	name              string
	controller        string
	action            string
	layer             string
	requestController string
	requestAction     string
}

func (h *Http) controllerTarget(name string) (controllerTarget, *controllerDispatchPlan) {
	h.dispatchPlanMu.RLock()
	cached := h.dispatchPlans[name]
	h.dispatchPlanMu.RUnlock()
	if cached != nil {
		return *cached.target, cached
	}
	return parseControllerHandler(name), nil
}

// 常见控制器只依次经过一条匿名字段路径，直接记录各层下标。
// 如遇回边，原遍历可能先构造旁支上的空指针，再返回兄弟字段完成注入。
// 此时保留按实际接收者遍历的顺序，避免省略这些可见的指针构造或可写性诊断。
// recursive 为空时仅回答该字段能否到达基础控制器，无需分配路径。
func controllerInjectionPath(typ reflect.Type, depth int, visits map[reflect.Type]bool, recursive *bool) ([]int, bool) {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if typ == baseControllerValueType {
		if recursive != nil {
			return make([]int, depth), true
		}
		return nil, true
	}
	if typ.Kind() != reflect.Struct {
		return nil, false
	}
	if active, seen := visits[typ]; seen {
		if active && recursive != nil {
			*recursive = true
		}
		return nil, false
	}
	visits[typ] = true
	for index := 0; index < typ.NumField(); index++ {
		field := typ.Field(index)
		if !field.Anonymous {
			continue
		}
		path, found := controllerInjectionPath(field.Type, depth+1, visits, recursive)
		if found {
			if path != nil {
				path[depth] = index
			}
			return path, true
		}
	}
	visits[typ] = false
	return nil, false
}
