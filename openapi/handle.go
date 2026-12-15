package openapi

import (
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/binding"
	"github.com/zhuhanxin0308/thinkgo/v3/middleware"
	"github.com/zhuhanxin0308/thinkgo/v3/route"
)

// Operation 声明接口元信息；请求字段与响应结构始终从真实处理器推导。
// SuccessStatus 为零时，数据返回默认 200，空返回默认 204。
type Operation struct {
	Method        string
	Path          string
	OperationID   string
	SuccessStatus int
	Summary       string
	Description   string
	Tags          []string
	Deprecated    bool
	Security      *openapi3.SecurityRequirements
	// ErrorStatuses 补充当前接口可能返回的 4xx、5xx 错误，沿用框架的错误响应结构。
	ErrorStatuses []int
}

// RouteRegistrar 由 Router 和 Group 实现，关联契约与路由在同一次注册中提交。
type RouteRegistrar interface {
	AddWithCommit(string, string, route.HandlerFunc, func(route.RouteInfo) error, ...middleware.Handler) (*route.Route, error)
}

// Handle 同时注册实际处理器和 OpenAPI 契约，保留请求、服务和模型自动注入。
// 处理器应返回具体 DTO、(DTO, error)、error 或无返回值；普通原始响应继续使用 Router.Add。
func Handle(target RouteRegistrar, registry *Registry, metadata Operation, callback any, handlers ...middleware.Handler) error {
	return HandleBatch(target, registry, []Endpoint{{Operation: metadata, Handler: callback}}, handlers...)
}

// Endpoint 将接口声明与实际业务处理器配对。
type Endpoint struct {
	Operation Operation
	Handler   any
}

// BatchRouteRegistrar 在同一个路由注册锁内校验整批路由，并只调用一次契约提交。
// 缺少此能力的第三方路由器仍可使用 Handle 注册单个接口。
type BatchRouteRegistrar interface {
	RouteRegistrar
	// SupportsBatchFor 必须确认实际注册对象支持批量行为，不能靠内嵌对象的方法提升隐式加入。
	SupportsBatchFor(target any) bool
	AddBatchWithCommit([]route.Registration, func([]route.RouteInfo) error, ...middleware.Handler) ([]*route.Route, error)
}

// HandleBatch 同时注册一批路由及其契约，任何一项失败都不发布。
func HandleBatch(target RouteRegistrar, registry *Registry, endpoints []Endpoint, handlers ...middleware.Handler) error {
	if target == nil || len(endpoints) == 0 {
		return ErrInvalidOperation
	}
	if registry == nil || registry.document == nil {
		return ErrInvalidDocument
	}
	batch, ok := target.(BatchRouteRegistrar)
	if len(endpoints) > 1 && (!ok || !batch.SupportsBatchFor(target)) {
		return fmt.Errorf("%w: 多个接口必须使用支持批量提交的路由器", ErrUnsupportedRoute)
	}
	routes := make([]route.Registration, len(endpoints))
	plans := make([]endpointPlan, len(endpoints))
	for i, endpoint := range endpoints {
		if err := plans[i].prepare(registry, endpoint); err != nil {
			return err
		}
		routes[i] = route.Registration{Method: plans[i].metadata.Method, Path: plans[i].metadata.Path, Handler: plans[i].handler}
	}
	commit := func(infos []route.RouteInfo) error {
		if len(infos) != len(plans) {
			return ErrInvalidOperation
		}
		changes := make([]registration, len(infos))
		for i, info := range infos {
			if err := plans[i].describe(registry, info, &changes[i]); err != nil {
				return err
			}
		}
		return registry.registerBatch(changes)
	}
	if len(routes) == 1 {
		r := routes[0]
		_, err := target.AddWithCommit(r.Method, r.Path, r.Handler, func(info route.RouteInfo) error { return commit([]route.RouteInfo{info}) }, handlers...)
		return err
	}
	_, err := batch.AddBatchWithCommit(routes, commit, handlers...)
	return err
}

type endpointPlan struct {
	metadata Operation
	symbol   string
	input    reflect.Type
	handler  *route.JSONHandler
}

// prepare 在持有路由锁前检查签名并解析源码元数据。
func (p *endpointPlan) prepare(registry *Registry, endpoint Endpoint) error {
	metadata, callback := endpoint.Operation, endpoint.Handler
	method, err := normalizeMethod(metadata.Method)
	if err != nil {
		return err
	}
	// 框架路由只把 :name 视为变量，禁止把文档花括号误注册成静态地址。
	if strings.ContainsAny(metadata.Path, "{}") {
		return fmt.Errorf("%w: 实际路由参数请使用 :name", ErrUnsupportedRoute)
	}
	handler, err := route.NewJSONHandler(callback, metadata.SuccessStatus)
	if err != nil {
		return err
	}
	if method == http.MethodHead && handler.OutputType() != nil {
		return fmt.Errorf("%w: HEAD 接口不能声明响应体", ErrInvalidOperation)
	}
	input, err := callbackInput(reflect.TypeOf(callback))
	if err != nil {
		return err
	}
	metadata, symbol, err := registry.commentedOperation(metadata, callback)
	if err != nil {
		return err
	}
	metadata.Method = method
	*p = endpointPlan{metadata: metadata, symbol: symbol, input: input, handler: handler}
	return nil
}

// describe 使用合并分组后的最终路径生成契约，尚不修改注册表。
func (p *endpointPlan) describe(registry *Registry, info route.RouteInfo, change *registration) error {
	metadata, symbol, input, handler := p.metadata, p.symbol, p.input, p.handler
	if info.Domain != "" || info.ExtensionRequired || strings.ContainsAny(info.Path, "{}") {
		return fmt.Errorf("%w: 域名分组、强制后缀或花括号路径未声明契约", ErrUnsupportedRoute)
	}
	path, err := normalizePath(info.Path)
	if err != nil {
		return err
	}
	if metadata.OperationID == "" && symbol != "" {
		metadata.OperationID = automaticOperationID(symbol, info.Method, path)
	}
	var docs binding.Documentation
	if registry.comments != nil {
		docs = registry.comments.Types
	}
	operation, schemas, err := documentedOperation(input, handler.OutputType(), metadata.OperationID, handler.SuccessStatus(), docs)
	if err != nil {
		return err
	}
	operation.Summary, operation.Description = metadata.Summary, metadata.Description
	operation.Tags = append([]string(nil), metadata.Tags...)
	operation.Deprecated, operation.Security = metadata.Deprecated, metadata.Security
	// 默认契约为所有接口提供 400 的 JSON 和纯文本格式，新增错误复用相同结构。
	const maxErrorStatus = 599
	for _, status := range metadata.ErrorStatuses {
		if status < http.StatusBadRequest || status > maxErrorStatus {
			return fmt.Errorf("%w: 错误状态码 %d 超出 4xx、5xx 范围", ErrInvalidOperation, status)
		}
		if operation.Responses.Status(status) != nil {
			continue
		}
		description := http.StatusText(status)
		if description == "" {
			description = fmt.Sprintf("HTTP %d", status)
		}
		content := operation.Responses.Status(http.StatusBadRequest).Value.Content
		operation.AddResponse(status, openapi3.NewResponse().WithDescription(description).WithContent(content))
	}
	// 字符串结果同样输出 JSON，保持实际响应与文档一致。
	response := operation.Responses.Value(strconv.Itoa(handler.SuccessStatus())).Value
	if text, exists := response.Content["text/plain"]; exists {
		delete(response.Content, "text/plain")
		response.Content["application/json"] = text
	}
	if err := validateOperationPath(path, operation); err != nil {
		return err
	}

	*change = registration{info.Method, path, operation, schemas}
	return nil
}

// callbackInput 只从显式 Input 推导请求，未声明请求参数时使用空输入计划。
// 独立标量参数缺少稳定的字段名契约，必须归入带来源标签的 Input。
func callbackInput(signature reflect.Type) (reflect.Type, error) {
	plan, err := binding.CompileCall(signature, false)
	if err != nil {
		return nil, err
	}
	for _, argument := range plan.Arguments {
		if argument.Kind == binding.ArgumentValue {
			return nil, fmt.Errorf("%w: 参数 %s 必须通过 binding.Input 声明来源", ErrInvalidOperation, argument.Type)
		}
	}
	return plan.Input, nil
}

// validateOperationPath 在任何状态发布前核对路径变量，避免启动导出才发现契约错配。
func validateOperationPath(path string, operation *openapi3.Operation) error {
	variables := make(map[string]bool)
	for _, segment := range strings.Split(path, "/") {
		if strings.HasPrefix(segment, "{") {
			variables[strings.TrimSuffix(strings.TrimPrefix(segment, "{"), "}")] = true
		}
	}
	for _, parameter := range operation.Parameters {
		if parameter.Value.In != "path" {
			continue
		}
		if !variables[parameter.Value.Name] {
			return fmt.Errorf("%w: 请求路径字段 %q 不在路由 %s 中", ErrInvalidOperation, parameter.Value.Name, path)
		}
		delete(variables, parameter.Value.Name)
	}
	if len(variables) != 0 {
		return fmt.Errorf("%w: 路由 %s 存在未声明的路径字段", ErrInvalidOperation, path)
	}
	return nil
}
