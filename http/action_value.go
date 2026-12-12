package http

import (
	"reflect"

	"github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"github.com/zhuhanxin0308/thinkgo/v3/route"
)

// 组件注册已校验方法和形参数量。保留原始下标，跳过注入参数时不能挪动后面的名字。
func (plan *controllerDispatchPlan) applyControllerAction(action framework.ControllerAction) {
	if plan.controllerType.Kind() == reflect.Pointer {
		plan.actionInvoke = action.Invoke
	}
	for index, name := range action.ParameterNames {
		argument := &plan.actionArguments[index]
		if argument.kind != controllerActionArgumentValue || name == "" || name == "_" {
			continue
		}
		argument.name = name
		if snake := db.ToSnakeCase(name); snake != name {
			argument.snakeName = snake
		}
	}
}

// actionValueSource 只在当前调用内记录剩余路径和参数来源。每次绑定仍读取最新请求值。
type actionValueSource struct {
	paths     []string
	pathsRead bool
	mode      string
}

func (s *actionValueSource) bind(h *Http, req *context.Request, matched *route.Route, arg controllerActionArgument) (reflect.Value, error) {
	if !s.pathsRead {
		s.paths, s.pathsRead = matched.ParameterNames(), true
	}
	name := arg.name
	var raw any
	var exists bool
	if len(s.paths) > 0 {
		// 即使可选路径段缺失也占据声明的位置，查询和正文不能冒充路径值。
		if arg.variadic {
			return bindVariadicPaths(req, s.paths, arg.parameterType)
		}
		name, s.paths = s.paths[0], s.paths[1:]
		raw, exists = req.RouteValue(name)
	} else if name != "" {
		if s.mode == "" {
			s.mode = h.controllerActionBindMode()
		}
		var err error
		raw, exists, err = s.lookup(req, name)
		if err == nil && !exists && arg.snakeName != "" {
			name = arg.snakeName
			raw, exists, err = s.lookup(req, name)
		}
		if err != nil {
			return reflect.Value{}, actionParameterError(name, "type", "查询参数编码无效")
		}
	}
	if !exists {
		if arg.variadic || arg.parameterType.Kind() == reflect.Pointer {
			return reflect.Zero(arg.parameterType), nil
		}
		return reflect.Value{}, actionParameterError(name, "required", "缺少动作参数")
	}
	converted, err := convertControllerActionValue(raw, arg.parameterType)
	if err != nil {
		return reflect.Value{}, actionParameterError(name, "type", "参数类型无效")
	}
	return converted, nil
}

func (s *actionValueSource) lookup(req *context.Request, name string) (any, bool, error) {
	switch s.mode {
	case "route":
		return nil, false, nil
	case "param":
		value, exists := req.InputValue(name)
		return value, exists, nil
	default:
		values, exists, err := req.QueryValuesFor(name)
		if len(values) == 1 {
			return values[0], exists, err
		}
		return values, exists, err
	}
}

func bindVariadicPaths(req *context.Request, names []string, target reflect.Type) (reflect.Value, error) {
	values := reflect.MakeSlice(target, len(names), len(names))
	count := 0
	for _, name := range names {
		raw, exists := req.RouteValue(name)
		if !exists {
			continue
		}
		value, err := convertControllerActionValue(raw, target.Elem())
		if err != nil {
			return reflect.Value{}, actionParameterError(name, "type", "参数类型无效")
		}
		values.Index(count).Set(value)
		count++
	}
	return values.Slice(0, count), nil
}
