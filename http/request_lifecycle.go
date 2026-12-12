package http

import (
	stdcontext "context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3"
	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/event"
	"github.com/zhuhanxin0308/thinkgo/v3/exception"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/cleanup"
	"github.com/zhuhanxin0308/thinkgo/v3/middleware"
)

type requestEndState struct {
	request     *fwcontext.Request
	terminators []middleware.TerminationCallback
	task        *framework.RequestTask
}

type requestRunState struct {
	request     *fwcontext.Request
	task        *framework.RequestTask
	delegated   bool
	hostManaged bool
	prepare     func(*fwcontext.Request) error
}

// Run 执行一次应用请求并返回 Response，对应 ThinkPHP Http::run。
// 省略请求或显式传 nil 时创建默认请求。响应发送由宿主负责，发送后必须调用 End。
// 未准入请求不保留全局状态；显式 Request 的已绑定清理仍由返回响应携带，供 End 消费。
func (h *Http) Run(requests ...*fwcontext.Request) (response *fwcontext.Response) {
	if len(requests) > 1 {
		panic(fmt.Errorf("Http.Run 最多只能接收一个 Request"))
	}
	var request *fwcontext.Request
	if len(requests) == 1 {
		request = requests[0]
	}
	state := &requestRunState{request: request}
	response = h.run(state, false, request == nil)
	if h != nil && !state.delegated && state.task == nil && state.request != nil {
		response.Identity().BindTerminalState(&h.unadmittedEndKey, newRequestEndState(state.request, nil))
	}
	return response
}

// run 复用完整请求生命周期；仅静态模式禁止缺失文件继续进入业务应用。
func (h *Http) run(state *requestRunState, publicOnly, defaultRequest bool) (response *fwcontext.Response) {
	handedOff := false
	defer func() {
		// 执行或异常渲染中的 Goexit 都不会把响应交还宿主。
		if state.task == nil || state.hostManaged {
			return
		}
		if state.request == nil {
			// Admission was granted, but constructing the default request failed.
			state.task.Release()
		} else if !handedOff {
			h.endUnreturnedRequest(state.request, state.task, response)
		}
	}()
	var recovered interface{}
	func() {
		// 恢复旧式 nil panic 后仍会返回此处，Goexit 则直接展开外层收尾。
		defer func() { recovered = recover() }()
		response = h.executeRequest(state, publicOnly, defaultRequest)
	}()
	if !state.delegated {
		if recovered == http.ErrAbortHandler {
			response = fwcontext.NewCommittedResponse(http.StatusOK)
			panic(recovered)
		}
		if recovered != nil {
			response = h.responseForRecoveredRequest(state.request, recovered)
		}
		if response == nil {
			response = internalServerErrorResponse()
		}
		if !state.hostManaged && state.task != nil && state.request != nil {
			// Each direct Run returns a new completion handle, even when a handler returns a
			// cached Response template. A copy made by the caller still shares this handle.
			response = response.WithFreshIdentity()
			h.rememberRequestEndState(response, state.request, state.task)
		}
	}
	handedOff = true
	return response
}

// 只有直接 Run 已登记的租约需要在此收尾。ServeHTTP 及多应用子宿主各自持有唯一的收尾责任。
func (h *Http) endUnreturnedRequest(request *fwcontext.Request, task *framework.RequestTask, response *fwcontext.Response) {
	if response == nil {
		response = internalServerErrorResponse()
	}
	endContext, cancel := requestEndContext(request, h.srvConf.RequestEndTimeout)
	defer cancel()
	if _, err := h.endRequestContext(endContext, response, newRequestEndState(request, task), h.requestEndPlan()); err != nil {
		_ = h.logHTTPErrorContext(endContext, "HTTP 请求收尾失败", err)
	}
}

func (h *Http) executeRequest(state *requestRunState, publicOnly, defaultRequest bool) (response *fwcontext.Response) {
	request := state.request
	if h == nil || h.app == nil {
		return internalServerErrorResponse()
	}
	if err := h.ensureInitialized(); err != nil {
		h.logHTTPError("初始化 HTTP 应用失败", err)
		return internalServerErrorResponse()
	}
	if h.applicationHost != nil {
		if !defaultRequest && request != nil && request.Raw() != nil && !h.isAllowedHost(request.Raw().Host) {
			return fwcontext.NewResponse().Code(http.StatusMisdirectedRequest).Content(http.StatusText(http.StatusMisdirectedRequest))
		}
		response, state.delegated = h.applicationHost.run(request)
		return response
	}
	var raw *http.Request
	if request == nil {
		var err error
		raw, err = http.NewRequest(http.MethodGet, "http://localhost/", nil)
		if err != nil {
			return internalServerErrorResponse()
		}
	} else {
		raw = request.Raw()
	}
	if raw == nil || raw.URL == nil {
		return fwcontext.NewResponse().Code(http.StatusBadRequest).Content(http.StatusText(http.StatusBadRequest))
	}
	if !defaultRequest && !state.hostManaged && !h.isAllowedHost(raw.Host) {
		return fwcontext.NewResponse().Code(http.StatusMisdirectedRequest).Content(http.StatusText(http.StatusMisdirectedRequest))
	}
	if !state.hostManaged {
		// 未准入的调用既不构造请求资源，也不进入待 End 表。
		task, err := h.acquireRequestTask(raw)
		if err != nil {
			return fwcontext.NewResponse().Code(http.StatusServiceUnavailable).Header("Retry-After", "1").Content(http.StatusText(http.StatusServiceUnavailable))
		}
		state.task = task
	}
	if request == nil {
		var err error
		request, err = h.newDefaultRequest(raw)
		if err != nil {
			h.logHTTPError("创建默认请求失败", err)
			return internalServerErrorResponse()
		}
		state.request = request
		raw = request.Raw()
		if raw == nil || raw.URL == nil {
			return fwcontext.NewResponse().Code(http.StatusBadRequest).Content(http.StatusText(http.StatusBadRequest))
		}
	} else if !state.hostManaged {
		if h.srvConf.MethodOverrideDisabled {
			_ = fwcontext.WithoutClientMethodOverride(request)
		}
		for _, option := range []fwcontext.RequestOption{
			fwcontext.WithTrustedProxySet(h.srvConf.TrustedProxySet),
			fwcontext.WithMultipartMemoryLimit(h.srvConf.MultipartMemory),
			fwcontext.WithMaxBodyBytes(h.srvConf.MaxBodyBytes),
		} {
			if err := option(request); err != nil {
				h.logHTTPError("应用直接请求安全配置失败", err)
				return internalServerErrorResponse()
			}
		}
	}
	if state.prepare != nil {
		if err := state.prepare(request); err != nil {
			h.logHTTPError("绑定目标应用请求作用域失败", err)
			return internalServerErrorResponse()
		}
	}
	if h.event != nil && h.event.HasListeners(event.EventHttpRun) {
		if err := h.event.DispatchProjectContext(requestEventContext(raw, false), event.NewHttpRunEvent()); err != nil {
			panic(err)
		}
	}

	var innerParseResponse *fwcontext.Response
	response = h.middleware.Then(request, func(current *fwcontext.Request) *fwcontext.Response {
		// ThinkPHP 在全局中间件内进入路由分发；请求解析和静态资源适配均属于该目标阶段。
		if parseErr := current.Parse(); parseErr != nil {
			innerParseResponse = responseForRequestParseError(parseErr)
			return innerParseResponse
		}
		if staticResponse := h.responseForPublicFile(current); staticResponse != nil {
			return staticResponse
		}
		if publicOnly {
			return responseForApplicationResolutionError(errApplicationNotFound)
		}
		if err := current.ApplyApplicationContext(); err != nil {
			h.logHTTPError("切换请求应用上下文失败", err)
			return fwcontext.NewResponse().Code(http.StatusBadRequest).Content(http.StatusText(http.StatusBadRequest))
		}
		var routeResponse *fwcontext.Response
		if h.appMiddleware == nil {
			routeResponse = h.routeRequest(current)
		} else {
			routeResponse = h.appMiddleware.Then(current, h.routeRequest)
		}
		if parseErr := current.ParseError(); parseErr != nil {
			if writer, exists := current.ResponseWriter(); exists {
				if responseWriterStarted(writer) {
					if routeResponse != nil && routeResponse.Committed() {
						return routeResponse
					}
					return fwcontext.NewCommittedResponse(responseWriterStatus(writer))
				}
			} else if routeResponse != nil && routeResponse.Committed() {
				return routeResponse
			}
			innerParseResponse = responseForRequestParseError(parseErr)
			return innerParseResponse
		}
		return routeResponse
	})
	if parseErr := request.ParseError(); parseErr != nil {
		if writer, exists := request.ResponseWriter(); exists && responseWriterStarted(writer) {
			if response != nil && response.Committed() {
				return response
			}
			return fwcontext.NewCommittedResponse(responseWriterStatus(writer))
		}
		if response != nil && response.Committed() {
			return response
		}
		expected := responseForRequestParseError(parseErr)
		if innerParseResponse != nil && response == innerParseResponse && response.GetStatus() == expected.GetStatus() {
			return response
		}
		preserveMiddlewareHeadersOnParseError(response, expected)
		return expected
	}
	if response == nil {
		return internalServerErrorResponse()
	}
	return response
}

func preserveMiddlewareHeadersOnParseError(source, target *fwcontext.Response) {
	if source == nil || target == nil {
		return
	}
	for name, values := range source.Headers() {
		canonical := http.CanonicalHeaderKey(name)
		if isHostManagedHeader(canonical) {
			continue
		}
		switch canonical {
		case "Content-Type", "Content-Length", "Content-Encoding", "Content-Disposition",
			"Etag", "Last-Modified", "Accept-Ranges", "Location":
			continue
		}
		for index, value := range values {
			if index == 0 {
				target.Header(canonical, value)
			} else {
				target.AddHeader(canonical, value)
			}
		}
	}
}

func responseWriterStarted(writer http.ResponseWriter) bool {
	for current := writer; current != nil; {
		switch typed := current.(type) {
		case *CompressionResponseWriter:
			if typed.hasStarted() {
				return true
			}
		case *statusTrackingResponseWriter:
			if typed.Written() {
				return true
			}
		}
		if bridge, ok := current.(interface{ FrameworkResponseWriter() http.ResponseWriter }); ok {
			next := bridge.FrameworkResponseWriter()
			if next == current {
				break
			}
			current = next
			continue
		}
		unwrapper, ok := current.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		next := unwrapper.Unwrap()
		if next == current {
			break
		}
		current = next
	}
	return false
}

// End 执行响应发送后的生命周期，对应 ThinkPHP Http::end。
// 响应已经提交，后续回调只能执行观测和资源清理，不能再改变客户端结果。
func (h *Http) End(response *fwcontext.Response) {
	if h == nil || response == nil {
		return
	}
	if h.applicationHost != nil && h.applicationHost.endAndReport(response) {
		return
	}
	state := h.takeRequestEndState(response)
	if state == nil {
		state, _ = response.Identity().TakeTerminalState(&h.unadmittedEndKey).(*requestEndState)
	}
	h.endWithState(response, state)
}

func (h *Http) endWithState(response *fwcontext.Response, state *requestEndState) {
	var request *fwcontext.Request
	if state != nil {
		request = state.request
	}
	endContext, cancelEnd := requestEndContext(request, h.srvConf.RequestEndTimeout)
	defer cancelEnd()
	if _, err := h.endRequestContext(endContext, response, state, h.requestEndPlan()); err != nil {
		// 错误日志复用同一收尾预算；若事件已耗尽截止时间，RecordContext
		// 会立即返回并累计拒绝数，不能在 End 返回前再开启第二段等待。
		_ = h.logHTTPErrorContext(endContext, "HTTP 请求收尾失败", err)
	}
}

// endRequestContext 只在收到监督任务的完成信号后返回 true；超时返回时回调可能仍持有响应头。
func (h *Http) endRequestContext(
	endContext stdcontext.Context,
	response *fwcontext.Response,
	state *requestEndState,
	plan event.TerminalPlan,
) (bool, error) {
	result := make(chan error, 1)
	go func() {
		var endErr error
		defer func() {
			if recovered := recover(); recovered != nil {
				endErr = errors.Join(endErr, fmt.Errorf("请求收尾监督任务 panic: %v", recovered))
			}
			result <- endErr
		}()
		h.runRequestEndLifecycle(endContext, response, state, plan, &endErr)
	}()
	select {
	case err := <-result:
		return true, err
	case <-endContext.Done():
		select {
		case err := <-result:
			return true, err
		default:
			return false, endContext.Err()
		}
	}
}

// endRequestInline 在已确认没有可阻塞扩展时同步完成轻量收尾，避免普通请求创建监督协程。
func (h *Http) endRequestInline(response *fwcontext.Response, plan event.TerminalPlan) error {
	if h == nil || response == nil {
		return nil
	}
	return h.endRequestInlineOwned(response, h.takeRequestEndState(response), plan)
}

func (h *Http) endRequestInlineOwned(response *fwcontext.Response, state *requestEndState, plan event.TerminalPlan) error {
	var err error
	h.runRequestEndLifecycle(stdcontext.Background(), response, state, plan, &err)
	return err
}

// runRequestEndLifecycle 在唯一监督任务中严格按 HttpEnd、terminate、cleanup 推进。
// endContext 只传递给扩展并约束外层等待，不能让当前步骤未返回时启动下一阶段。
func (h *Http) runRequestEndLifecycle(
	endContext stdcontext.Context,
	response *fwcontext.Response,
	state *requestEndState,
	plan event.TerminalPlan,
	endErr *error,
) {
	if state != nil {
		defer state.task.Release()
		if request := state.request; request != nil {
			// Goexit 会继续展开 defer。先登记资源清理，再登记终结回调，保持执行及租约归还顺序。
			defer cleanup.Run(endErr, "请求资源清理", func() error {
				return wrapRequestEndError("请求资源清理", runRequestEndStage(func() error {
					return waitRequestCleanup(endContext, request)
				}))
			})
			if len(state.terminators) != 0 {
				defer h.runTerminators(endContext, request, response, state.terminators, 0, endErr)
			}
		}
	}

	if plan.HasListeners() {
		// 只消费准入时捕获的监听器，普通请求不承担未使用的载荷分配。
		endEvent := event.NewHttpEndEvent(response.GetStatus())
		endEvent.Data = response
		// 监听器可能退出整个监督协程，此时返回值无法交付，使用分发器在同一栈上留下的完整结果。
		var eventErr error
		defer func() {
			if eventErr != nil {
				*endErr = errors.Join(*endErr, wrapRequestEndError("HttpEnd 事件", eventErr))
			}
		}()
		eventErr = runRequestEndStage(func() error {
			return plan.DispatchSerialContext(cleanup.WithTerminalResult(endContext, &eventErr), endEvent)
		})
	}
	// 访问日志保持异步批处理；显式 Flush 仅作为调用方屏障，应用关停时
	// Log.Close 会可靠排空已接受条目，不能在每个请求上退化为 fsync。
}

func (h *Http) newDefaultRequest(raw *http.Request) (*fwcontext.Request, error) {
	scope, err := h.app.NewScope()
	if err != nil {
		return nil, err
	}
	request, err := h.newRequest(
		scope,
		raw,
		fwcontext.WithTrustedProxySet(h.srvConf.TrustedProxySet),
		fwcontext.WithMultipartMemoryLimit(h.srvConf.MultipartMemory),
		fwcontext.WithMaxBodyBytes(h.srvConf.MaxBodyBytes),
		fwcontext.WithEnvService(h.app.Env()),
		fwcontext.WithTrustedIdleServiceScope(scope, scope),
	)
	if err != nil {
		return nil, fmt.Errorf("创建请求上下文失败: %w", errors.Join(err, scope.Close()))
	}
	return request, nil
}

// newRequest 通过应用 request Provider 创建请求对象，并把当前请求作用域传入工厂。
func (h *Http) newRequest(scope *framework.ContainerScope, raw *http.Request, options ...fwcontext.RequestOption) (*fwcontext.Request, error) {
	if scope == nil {
		return nil, framework.ErrContainerScopeClosed
	}
	if h.srvConf.MethodOverrideDisabled {
		options = append(options, fwcontext.WithoutClientMethodOverride)
	}
	parameters := make([]interface{}, 0, len(options)+1)
	parameters = append(parameters, raw)
	for _, option := range options {
		parameters = append(parameters, option)
	}
	requestContext := stdcontext.Background()
	if raw != nil {
		requestContext = raw.Context()
	}
	// 请求工厂异常退出时，调用方无法获得 Request，作用域仍归创建它的宿主所有。
	providerReturned := false
	defer func() {
		if !providerReturned {
			if err := scope.Close(); err != nil {
				h.logHTTPError("关闭中断的请求工厂作用域失败", err)
			}
		}
	}()
	created, err := scope.MakeContext(requestContext, string(framework.ServiceRequest), parameters...)
	providerReturned = true
	if err != nil {
		return nil, fmt.Errorf("解析应用请求对象失败: %w", err)
	}
	request, ok := created.(*fwcontext.Request)
	if !ok || request == nil {
		return nil, fmt.Errorf("应用请求对象类型错误: %T", created)
	}
	// 工厂自定义构造时也不能放宽宿主禁用的客户端覆写。
	if h.srvConf.MethodOverrideDisabled {
		_ = fwcontext.WithoutClientMethodOverride(request)
	}
	return request, nil
}

func (h *Http) responseForPublicFile(request *fwcontext.Request) *fwcontext.Response {
	if request == nil {
		return nil
	}
	raw := request.Raw()
	writer, hasWriter := request.ResponseWriter()
	if raw == nil || raw.URL == nil || !hasWriter || (raw.Method != http.MethodGet && raw.Method != http.MethodHead) {
		return nil
	}
	staticPath := raw.URL.Path
	if staticPath == "/" {
		staticPath = "/index.html"
	}
	status := h.servePublicFile(writer, raw, staticPath)
	if status == 0 {
		return nil
	}
	return fwcontext.NewCommittedResponse(status)
}

func (h *Http) responseForRecoveredRequest(request *fwcontext.Request, recovered interface{}) *fwcontext.Response {
	if h == nil {
		return internalServerErrorResponse()
	}
	var raw *http.Request
	if request != nil {
		raw = request.Raw()
	}
	response, err := exception.RenderResponse(h.recoveredExceptionHandler(), raw, recovered)
	if err != nil {
		h.logHTTPError("异常渲染失败", err)
	}
	return response
}

func responseFromHTTPRecorder(recorder *httptest.ResponseRecorder) *fwcontext.Response {
	return exception.ResponseFromRecorder(recorder)
}

func isHostManagedHeader(name string) bool {
	return exception.IsHostManagedHeader(name)
}

func internalServerErrorResponse() *fwcontext.Response {
	return exception.InternalServerErrorResponse()
}

func newRequestEndState(request *fwcontext.Request, task *framework.RequestTask) *requestEndState {
	if request == nil {
		return nil
	}
	return &requestEndState{request: request, task: task, terminators: middleware.RequestTerminationCallbacks(request)}
}

func (h *Http) rememberRequestEndState(response *fwcontext.Response, request *fwcontext.Request, task *framework.RequestTask) {
	if h == nil || response == nil || request == nil {
		return
	}
	identity := response.Identity()
	state := newRequestEndState(request, task)
	h.endStateMu.Lock()
	if h.endStates == nil {
		h.endStates = make(map[*fwcontext.ResponseIdentity]*requestEndState)
	}
	h.endStates[identity] = state
	h.endStateMu.Unlock()
}

func (h *Http) takeRequestEndState(response *fwcontext.Response) *requestEndState {
	if h == nil || response == nil {
		return nil
	}
	identity := response.Identity()
	if identity == nil {
		return nil
	}
	h.endStateMu.Lock()
	state := h.endStates[identity]
	delete(h.endStates, identity)
	h.endStateMu.Unlock()
	return state
}

func requestEndContext(request *fwcontext.Request, timeout time.Duration) (stdcontext.Context, stdcontext.CancelFunc) {
	if timeout <= 0 {
		timeout = defaultRequestEndTimeout
	}
	base := stdcontext.Background()
	if request == nil {
		return stdcontext.WithTimeout(base, timeout)
	}
	base = stdcontext.WithoutCancel(request.Context())
	return stdcontext.WithTimeout(base, timeout)
}

// requestEndPlan 在收尾准入点捕获一次集合，之后的动态变更由下一次收尾计划观察。
func (h *Http) requestEndPlan() event.TerminalPlan {
	if h == nil || h.event == nil {
		return event.TerminalPlan{}
	}
	// 非空调度器和框架固定事件名满足 PlanTerminal 的全部验证条件。
	plan, _ := h.event.PlanTerminal(event.EventHttpEnd)
	return plan
}

// requestEndRequiresSupervisor 只要计划内存在可阻塞事件，或存在终结回调、请求资源，
// 就保留独立截止时间和后台监督；普通空闲请求走同步零分配路径。
func (h *Http) requestEndRequiresSupervisor(state *requestServeState, plan event.TerminalPlan) bool {
	if plan.HasListeners() {
		return true
	}
	if state == nil || state.req == nil {
		return false
	}
	if len(middleware.RequestTerminationCallbacks(state.req)) > 0 {
		return true
	}
	return state.req.CleanupRequiresSupervisor()
}

func runRequestEndStage(stage func() error) (stageErr error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			stageErr = fmt.Errorf("请求收尾阶段 panic: %v", recovered)
		}
	}()
	if stage == nil {
		return nil
	}
	return stage()
}

func waitRequestCleanup(ctx stdcontext.Context, request *fwcontext.Request) error {
	cleanupErr := request.CleanupContext(ctx)
	if contextErr := ctx.Err(); contextErr != nil && errors.Is(cleanupErr, contextErr) {
		// CleanupContext 只让当前监督者结束等待；这里仍位于 HTTP 后台监督任务中，
		// 必须等待请求清理真实完成后才能宣告整条收尾链结束。
		cleanupErr = errors.Join(cleanupErr, request.Cleanup())
	}
	return cleanupErr
}

func wrapRequestEndError(stage string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s失败: %w", stage, err)
}
