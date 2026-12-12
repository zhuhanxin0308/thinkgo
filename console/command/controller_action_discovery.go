package command

import (
	"fmt"
	"go/types"
	"strings"

	"github.com/zhuhanxin0308/thinkgo/v3/binding"
)

type discoveredControllerActions struct {
	name     string
	receiver string
	methods  []*types.Func
}

// controllerActions 使用指针方法集，包含值接收者、别名和业务基类提升的方法。
// 框架基类的辅助方法不属于业务动作，不为每个控制器复制一套。
func (inspected applicationPackageSemantics) controllerActions(names []string, prefix, alias string) []discoveredControllerActions {
	var controllers []discoveredControllerActions
	for _, name := range names {
		controller := inspected.packageGo.Scope().Lookup(name).Type()
		methods := types.NewMethodSet(types.NewPointer(controller))
		group := discoveredControllerActions{name: prefix + name, receiver: "(*" + alias + "." + name + ")"}
		for i := range methods.Len() {
			method := methods.At(i).Obj().(*types.Func)
			if method.Exported() && (method.Pkg() == nil || method.Pkg().Path() != frameworkImportPath) {
				group.methods = append(group.methods, method)
			}
		}
		if len(group.methods) != 0 {
			controllers = append(controllers, group)
		}
	}
	return controllers
}

// controllerCallShape 只描述调用语法。形参、接收者和返回值的实际类型由 Go
// 从方法表达式推断，生成文件不必导入业务依赖，也能调用含私有类型的方法。
type controllerCallShape struct {
	count    int
	variadic bool
	value    bool
	failure  bool
	nilError bool
}

func controllerMethodShape(signature *types.Signature) (controllerCallShape, bool) {
	results := signature.Results()
	shape := controllerCallShape{count: signature.Params().Len(), variadic: signature.Variadic()}
	if shape.count > binding.MaximumCallParameters || results.Len() > 2 {
		return shape, false
	}
	if results.Len() == 0 {
		return shape, true
	}
	last := results.At(results.Len() - 1).Type()
	shape.failure = types.Implements(last, types.Universe.Lookup("error").Type().Underlying().(*types.Interface))
	shape.value = results.Len() == 2 || !shape.failure
	if shape.failure {
		// 返回具体的空指针等价于无错误。声明为接口的返回值则保留其中的动态类型。
		switch last.Underlying().(type) {
		case *types.Pointer, *types.Map, *types.Slice, *types.Chan, *types.Signature:
			shape.nilError = true
		}
	}
	return shape, results.Len() == 1 || shape.failure
}

func buildControllerActionSources(controllers []discoveredControllerActions) (string, string) {
	if len(controllers) == 0 {
		return "", ""
	}
	var actions, adapters strings.Builder
	helpers := make(map[controllerCallShape]string)
	actions.WriteString("ControllerActions: map[string]map[string]framework.ControllerAction{\n")
	for _, controller := range controllers {
		fmt.Fprintf(&actions, "%q: {\n", controller.name)
		for _, method := range controller.methods {
			signature := method.Signature()
			fmt.Fprintf(&actions, "%q: {", method.Name())
			if params := signature.Params(); params.Len() != 0 {
				actions.WriteString("ParameterNames: []string{")
				for index := range params.Len() {
					fmt.Fprintf(&actions, "%q,", params.At(index).Name())
				}
				actions.WriteString("},")
			}
			if shape, supported := controllerMethodShape(signature); supported {
				helper, exists := helpers[shape]
				if !exists {
					helper = fmt.Sprintf("thinkgoInvoke%d", len(helpers))
					helpers[shape] = helper
					shape.writeAdapter(&adapters, helper)
				}
				fmt.Fprintf(&actions, "Invoke: %s(%s.%s),", helper, controller.receiver, method.Name())
			}
			actions.WriteString("},\n")
		}
		actions.WriteString("},\n")
	}
	actions.WriteString("},\n")
	for shape := range helpers {
		if shape.count != 0 {
			adapters.WriteString(controllerArgumentSource)
			break
		}
	}
	return actions.String(), adapters.String()
}

// writeAdapter 每种签名形状只生成一次，方法表达式在应用注册时绑定。
func (shape controllerCallShape) writeAdapter(out *strings.Builder, name string) {
	generics, parameters, arguments := "C", "C", "controller.(C)"
	for index := range shape.count {
		param := fmt.Sprintf("A%d", index)
		generics += ", " + param
		if shape.variadic && index == shape.count-1 {
			parameters += ", ..." + param
			arguments += fmt.Sprintf(", thinkgoArgument[[]%s](arguments[%d])...", param, index)
		} else {
			parameters += ", " + param
			arguments += fmt.Sprintf(", thinkgoArgument[%s](arguments[%d])", param, index)
		}
	}
	var results string
	if shape.value {
		generics += ", R"
		results = "R"
	}
	generics += " any"
	if shape.failure {
		generics += ", E error"
		results = "E"
		if shape.value {
			results = "(R,E)"
		}
	}
	fmt.Fprintf(out, "\nfunc %s[%s](action func(%s) %s) func(any, []reflect.Value) (any, error) {\n", name, generics, parameters, results)
	out.WriteString("return func(controller any, arguments []reflect.Value) (any, error) {\n")
	value, failure := "nil", "nil"
	switch {
	case shape.value && shape.failure:
		value, failure = "value", "err"
		out.WriteString("value, err := ")
	case shape.value:
		value = "value"
		out.WriteString("value := ")
	case shape.failure:
		failure = "err"
		out.WriteString("err := ")
	}
	fmt.Fprintf(out, "action(%s)\n", arguments)
	if shape.nilError {
		fmt.Fprintf(out, "if reflect.ValueOf(err).IsNil() { return %s, nil }\n", value)
	}
	fmt.Fprintf(out, "return %s, %s\n}\n}\n", value, failure)
}

const controllerArgumentSource = `
// thinkgoArgument 直接读取精确类型。空接口和可赋值但类型不相同的值按 Go 赋值规则处理。
func thinkgoArgument[T any](value reflect.Value) T {
	if argument, ok := reflect.TypeAssert[T](value); ok {
		return argument
	}
	var target T
	reflect.ValueOf(&target).Elem().Set(value)
	return target
}
`
