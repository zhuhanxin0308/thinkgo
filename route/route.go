package route

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/middleware"
)

const (
	anyMethod                = "*"
	maxRoutePathLength       = 2048
	maxRouteSegments         = 64
	maxOptionalRouteSegments = 8
	maxRoutePatternLength    = 512
	maxRouteNameLength       = 128
)

var (
	ErrRouterFrozen           = errors.New("路由器已冻结")
	ErrInvalidRoute           = errors.New("路由定义非法")
	ErrDuplicateRoute         = errors.New("路由重复")
	ErrDuplicateRouteName     = errors.New("路由名称重复")
	ErrInvalidRouteHandler    = errors.New("路由处理器非法")
	ErrInvalidRouteMiddleware = errors.New("路由中间件非法")
	ErrInvalidRoutePattern    = errors.New("路由参数约束非法")
	ErrRouteTooComplex        = errors.New("路由结构过于复杂")
	ErrNilRequest             = errors.New("路由匹配请求不能为空")
	ErrInvalidRequestPath     = errors.New("请求路径非法")
	ErrInvalidRouteParameter  = errors.New("路由参数非法")
	ErrInvalidRouteDomain     = errors.New("路由域名非法")
	ErrInvalidResourceAction  = errors.New("资源路由动作非法")
)

// HandlerFunc 描述路由处理器，支持 controller/action、ThinkPHP 风格回调和 net/http 处理器。
type HandlerFunc interface{}

// Route 是注册完成后的路由对象；字段封闭以防冻结后被绕过修改。
type Route struct {
	router             *Router
	method             string
	path               string
	handler            HandlerFunc
	middlewares        []routeMiddleware
	middlewarePipeline *middleware.Pipeline
	auto               bool
	name               string
	patterns           map[string]string
	compiled           map[string]*regexp.Regexp
	explicitPatterns   map[string]bool
	patternDepth       map[string]int
	domain             string
	domainDepth        int
	explicitDomain     bool
	ext                string
	extDepth           int
	extensionRequired  bool
	explicitExt        bool
	literalExtension   bool
	jsonContract       bool
	pathParts          []routePart
	trailingSlash      bool
	controllerLayer    string
	order              int
	removed            bool
	isMiss             bool
	missPrefix         string
	missParts          []routePart
}

type routePart struct {
	literal  string
	param    string
	optional bool
}

// ParameterNames 返回路由变量的声明顺序，供控制器动作按 ThinkPHP 的
// 参数绑定规则稳定注入标量值。返回值是副本，调用方不能修改路由定义。
func (r *Route) ParameterNames() []string {
	if r == nil {
		return nil
	}
	parts := r.pathParts
	if r.isMiss {
		parts = r.missParts
		if len(parts) == 0 && r.missPrefix != "" {
			if parsed, _, err := parseRoutePath(r.missPrefix); err == nil {
				parts = parsed
			}
		}
	} else if len(parts) == 0 && r.path != "" {
		parsed, _, err := parseRoutePath(r.path)
		if err == nil {
			parts = parsed
		}
	}
	names := make([]string, 0, len(parts))
	for _, part := range parts {
		if part.param != "" {
			names = append(names, part.param)
		}
	}
	return names
}

// RouteInfo 是不暴露内部可变状态的路由列表快照。
type RouteInfo struct {
	Method            string
	Path              string
	Handler           HandlerFunc
	Name              string
	Domain            string
	Extension         string
	ExtensionRequired bool
	Auto              bool
	MiddlewareCount   int
	// Patterns 仅包含显式参数约束，不含路由器默认约束，且与内部映射完全隔离。
	Patterns map[string]string
}

// Router 管理注册期路由，并在 Freeze 后提供只读匹配索引。
type Router struct {
	mu sync.RWMutex

	routes        []*Route
	staticRoutes  map[string]map[string][]*Route
	dynamicRoutes map[string][]*Route
	dynamicIndex  *routeIndex
	hasDomains    bool
	namedRoutes   map[string]*Route
	cachedNames   map[string]*Route
	missRoute     *Route
	missRoutes    map[string]*Route
	missList      []*Route
	frozen        atomic.Bool
	freezeErr     error

	autoRoute              bool
	defaultController      string
	defaultAction          string
	caseSensitive          bool
	completeMatch          bool
	removeSlash            bool
	defaultExtension       string
	defaultPattern         string
	compiledDefaultPattern *regexp.Regexp
	controllerLayer        string
}

// Group 是不可变的路由注册作用域，可安全嵌套且不会污染其他协程的注册上下文。
type Group struct {
	router            *Router
	prefix            string
	scopeDepth        int
	domain            string
	domainDepth       int
	ext               string
	extDepth          int
	extensionRequired bool
	patterns          map[string]string
	patternDepth      map[string]int
	middlewares       []routeMiddleware
}

type routeDefinition struct {
	method            string
	path              string
	handler           HandlerFunc
	middlewares       []routeMiddleware
	domain            string
	domainDepth       int
	ext               string
	extDepth          int
	extensionRequired bool
	patterns          map[string]string
	patternDepth      map[string]int
}

// NewRouter 创建处于注册状态的路由器；默认强制显式路由，不进行自动控制器调度。
func NewRouter() *Router {
	return &Router{
		routes:                 make([]*Route, 0),
		staticRoutes:           make(map[string]map[string][]*Route),
		dynamicRoutes:          make(map[string][]*Route),
		namedRoutes:            make(map[string]*Route),
		missRoutes:             make(map[string]*Route),
		autoRoute:              false,
		defaultController:      "Index",
		defaultAction:          "index",
		caseSensitive:          false,
		completeMatch:          false,
		removeSlash:            false,
		defaultExtension:       "html",
		defaultPattern:         `[\w\.]+`,
		compiledDefaultPattern: regexp.MustCompile(`^(?:[\w\.]+)$`),
		controllerLayer:        "controller",
	}
}

// EnableAutoRoute 在注册期显式选择自动调度；默认关闭，冻结后不可更改。
func (r *Router) EnableAutoRoute(enable bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozen.Load() {
		return ErrRouterFrozen
	}
	r.autoRoute = enable
	return nil
}

// SetDefaultController 设置自动路由默认控制器。
func (r *Router) SetDefaultController(name string) error {
	if !isValidAutoControllerName(name) {
		return fmt.Errorf("%w: 默认控制器 %q 非法", ErrInvalidRouteHandler, name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozen.Load() {
		return ErrRouterFrozen
	}
	r.defaultController = name
	return nil
}

// SetDefaultAction 设置自动路由默认动作。
func (r *Router) SetDefaultAction(name string) error {
	if !isValidAutoRouteSegment(name) {
		return fmt.Errorf("%w: 默认动作 %q 非法", ErrInvalidRouteHandler, name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozen.Load() {
		return ErrRouterFrozen
	}
	r.defaultAction = name
	return nil
}

// SetCaseSensitive 设置静态路由和字面量段是否区分大小写。
func (r *Router) SetCaseSensitive(caseSensitive bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozen.Load() {
		return ErrRouterFrozen
	}
	if !caseSensitive && r.caseSensitive {
		for index := 0; index < len(r.routes); index++ {
			for previous := 0; previous < index; previous++ {
				if sameRouteIdentityWithOptions(r.routes[previous], r.routes[index], false, r.removeSlash) {
					return fmt.Errorf("%w: %s %s domain=%q", ErrDuplicateRoute, r.routes[index].method, r.routes[index].displayPath(), r.routes[index].domain)
				}
			}
		}
	}
	r.caseSensitive = caseSensitive
	return nil
}

// SetCompleteMatch 设置路由是否必须完整消费请求路径。
func (r *Router) SetCompleteMatch(completeMatch bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozen.Load() {
		return ErrRouterFrozen
	}
	r.completeMatch = completeMatch
	return nil
}

// SetRemoveSlash 设置是否忽略请求和路由末尾的斜杠差异。
func (r *Router) SetRemoveSlash(removeSlash bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozen.Load() {
		return ErrRouterFrozen
	}
	if removeSlash && !r.removeSlash {
		for index := 0; index < len(r.routes); index++ {
			for previous := 0; previous < index; previous++ {
				if sameRouteIdentityWithOptions(r.routes[previous], r.routes[index], r.caseSensitive, true) {
					return fmt.Errorf("%w: %s %s domain=%q", ErrDuplicateRoute, r.routes[index].method, r.routes[index].displayPath(), r.routes[index].domain)
				}
			}
		}
	}
	r.removeSlash = removeSlash
	return nil
}

// SetDefaultExtension 设置全局 URL 后缀；全局后缀可选，显式 WithExtension 仍为强制约束。
func (r *Router) SetDefaultExtension(extension string) error {
	normalized, err := normalizeOptionalRouteExtension(extension)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozen.Load() {
		return ErrRouterFrozen
	}
	r.defaultExtension = normalized
	return nil
}

// SetDefaultPattern 设置没有显式 Pattern 的路由变量约束。
func (r *Router) SetDefaultPattern(pattern string) error {
	if pattern == "" || len(pattern) > maxRoutePatternLength || strings.Contains(pattern, "(?P<") || strings.Contains(pattern, "(?<") {
		return fmt.Errorf("%w: 默认路由变量约束非法", ErrInvalidRoutePattern)
	}
	compiled, err := regexp.Compile("^(?:" + pattern + ")$")
	if err != nil {
		return fmt.Errorf("%w: 默认路由变量约束: %v", ErrInvalidRoutePattern, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozen.Load() {
		return ErrRouterFrozen
	}
	r.defaultPattern = pattern
	r.compiledDefaultPattern = compiled
	return nil
}

// SetControllerLayer 设置自动路由的控制器层查找前缀。
func (r *Router) SetControllerLayer(layer string) error {
	layer = strings.TrimSpace(layer)
	if layer != "" && !isValidAutoControllerName(layer) {
		return fmt.Errorf("%w: 控制器层 %q 非法", ErrInvalidRouteHandler, layer)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozen.Load() {
		return ErrRouterFrozen
	}
	r.controllerLayer = layer
	return nil
}

func (r *Router) Add(method, path string, handler HandlerFunc, handlers ...middleware.Handler) (*Route, error) {
	return r.rootGroup().Add(method, path, handler, handlers...)
}

func (r *Router) Get(path string, handler HandlerFunc, handlers ...middleware.Handler) (*Route, error) {
	return r.Add(http.MethodGet, path, handler, handlers...)
}

func (r *Router) Post(path string, handler HandlerFunc, handlers ...middleware.Handler) (*Route, error) {
	return r.Add(http.MethodPost, path, handler, handlers...)
}

func (r *Router) Put(path string, handler HandlerFunc, handlers ...middleware.Handler) (*Route, error) {
	return r.Add(http.MethodPut, path, handler, handlers...)
}

func (r *Router) Delete(path string, handler HandlerFunc, handlers ...middleware.Handler) (*Route, error) {
	return r.Add(http.MethodDelete, path, handler, handlers...)
}

func (r *Router) Patch(path string, handler HandlerFunc, handlers ...middleware.Handler) (*Route, error) {
	return r.Add(http.MethodPatch, path, handler, handlers...)
}

func (r *Router) Options(path string, handler HandlerFunc, handlers ...middleware.Handler) (*Route, error) {
	return r.Add(http.MethodOptions, path, handler, handlers...)
}

func (r *Router) Head(path string, handler HandlerFunc, handlers ...middleware.Handler) (*Route, error) {
	return r.Add(http.MethodHead, path, handler, handlers...)
}

func (r *Router) Any(path string, handler HandlerFunc, handlers ...middleware.Handler) (*Route, error) {
	return r.Add(anyMethod, path, handler, handlers...)
}

// Group 创建前缀隔离的注册作用域。
func (r *Router) Group(prefix string, fn func(*Group) error, handlers ...middleware.Handler) error {
	return r.rootGroup().Group(prefix, fn, handlers...)
}

// Domain 创建域名隔离的注册作用域。
func (r *Router) Domain(domain string, fn func(*Group) error, handlers ...middleware.Handler) error {
	return r.rootGroup().Domain(domain, fn, handlers...)
}

// DomainGroup 创建域名与前缀同时隔离的注册作用域。
func (r *Router) DomainGroup(domain, prefix string, fn func(*Group) error, handlers ...middleware.Handler) error {
	return r.rootGroup().DomainGroup(domain, prefix, fn, handlers...)
}

func (r *Router) Rule(path string, handler HandlerFunc, methods string, handlers ...middleware.Handler) ([]*Route, error) {
	return r.rootGroup().Rule(path, handler, methods, handlers...)
}

// Redirect 注册经过状态码和目标校验的重定向路由。
func (r *Router) Redirect(path, target string, codes ...int) (*Route, error) {
	return r.rootGroup().Redirect(path, target, codes...)
}

// RootGroup 返回路由器根注册作用域副本，供门面层派生链式前置修饰分组。
func (r *Router) RootGroup() *Group {
	if r == nil {
		return nil
	}
	return r.rootGroup()
}

func (r *Router) rootGroup() *Group {
	return &Group{router: r, scopeDepth: 1}
}

func (g *Group) effectiveScopeDepth() int {
	if g == nil || g.scopeDepth <= 0 {
		return 1
	}
	return g.scopeDepth
}

func (g *Group) clone() *Group {
	if g == nil {
		return nil
	}
	copied := *g
	copied.middlewares = slices.Clone(g.middlewares)
	copied.patterns = cloneRoutePatterns(g.patterns)
	copied.patternDepth = clonePatternDepth(g.patternDepth)
	return &copied
}

func clonePatternDepth(depths map[string]int) map[string]int {
	if len(depths) == 0 {
		return nil
	}
	cloned := make(map[string]int, len(depths))
	for name, depth := range depths {
		cloned[name] = depth
	}
	return cloned
}

func cloneRoutePatterns(patterns map[string]string) map[string]string {
	if len(patterns) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(patterns))
	for name, pattern := range patterns {
		cloned[name] = pattern
	}
	return cloned
}

func (g *Group) newDefinition(method, path string, handler HandlerFunc, handlers []middleware.Handler) routeDefinition {
	return routeDefinition{
		method:            method,
		path:              joinRouteDefinitionPath(g.prefix, path),
		handler:           handler,
		middlewares:       mergeMiddleware(g.middlewares, handlers),
		domain:            g.domain,
		domainDepth:       g.domainDepth,
		ext:               g.ext,
		extDepth:          g.extDepth,
		extensionRequired: g.extensionRequired,
		patterns:          cloneRoutePatterns(g.patterns),
		patternDepth:      clonePatternDepth(g.patternDepth),
	}
}

func (g *Group) Add(method, path string, handler HandlerFunc, handlers ...middleware.Handler) (*Route, error) {
	definitions := []routeDefinition{g.newDefinition(method, path, handler, handlers)}
	routes, err := g.router.registerDefinitions(definitions)
	if err != nil {
		return nil, err
	}
	return routes[0], nil
}

func (g *Group) Get(path string, handler HandlerFunc, handlers ...middleware.Handler) (*Route, error) {
	return g.Add(http.MethodGet, path, handler, handlers...)
}

func (g *Group) Post(path string, handler HandlerFunc, handlers ...middleware.Handler) (*Route, error) {
	return g.Add(http.MethodPost, path, handler, handlers...)
}

func (g *Group) Put(path string, handler HandlerFunc, handlers ...middleware.Handler) (*Route, error) {
	return g.Add(http.MethodPut, path, handler, handlers...)
}

func (g *Group) Delete(path string, handler HandlerFunc, handlers ...middleware.Handler) (*Route, error) {
	return g.Add(http.MethodDelete, path, handler, handlers...)
}

func (g *Group) Patch(path string, handler HandlerFunc, handlers ...middleware.Handler) (*Route, error) {
	return g.Add(http.MethodPatch, path, handler, handlers...)
}

func (g *Group) Options(path string, handler HandlerFunc, handlers ...middleware.Handler) (*Route, error) {
	return g.Add(http.MethodOptions, path, handler, handlers...)
}

func (g *Group) Head(path string, handler HandlerFunc, handlers ...middleware.Handler) (*Route, error) {
	return g.Add(http.MethodHead, path, handler, handlers...)
}

func (g *Group) Any(path string, handler HandlerFunc, handlers ...middleware.Handler) (*Route, error) {
	return g.Add(anyMethod, path, handler, handlers...)
}

func (g *Group) Group(prefix string, fn func(*Group) error, handlers ...middleware.Handler) error {
	return g.scoped("", prefix, fn, handlers...)
}

func (g *Group) Domain(domain string, fn func(*Group) error, handlers ...middleware.Handler) error {
	return g.scoped(domain, "", fn, handlers...)
}

func (g *Group) DomainGroup(domain, prefix string, fn func(*Group) error, handlers ...middleware.Handler) error {
	return g.scoped(domain, prefix, fn, handlers...)
}

func (g *Group) scoped(domain, prefix string, fn func(*Group) error, handlers ...middleware.Handler) error {
	if fn == nil {
		return fmt.Errorf("%w: 分组回调不能为空", ErrInvalidRoute)
	}
	if err := validateMiddleware(handlers); err != nil {
		return err
	}
	nextScopeDepth := g.effectiveScopeDepth() + 1
	nextDomain := g.domain
	nextDomainDepth := g.domainDepth
	if strings.TrimSpace(domain) != "" {
		validated, err := normalizeAndValidateRouteDomain(domain)
		if err != nil {
			return err
		}
		nextDomain = validated
		nextDomainDepth = nextScopeDepth
	}
	nextPrefix := joinRoutePath(g.prefix, prefix)
	if nextPrefix == "/" {
		nextPrefix = ""
	}
	if nextPrefix != "" {
		if _, _, err := parseRoutePath(nextPrefix); err != nil {
			return err
		}
	}
	next := &Group{
		router:            g.router,
		prefix:            nextPrefix,
		scopeDepth:        nextScopeDepth,
		domain:            nextDomain,
		domainDepth:       nextDomainDepth,
		ext:               g.ext,
		extDepth:          g.extDepth,
		extensionRequired: g.extensionRequired,
		patterns:          cloneRoutePatterns(g.patterns),
		patternDepth:      clonePatternDepth(g.patternDepth),
		middlewares:       mergeMiddleware(g.middlewares, handlers),
	}
	return fn(next)
}

func (g *Group) Rule(path string, handler HandlerFunc, methods string, handlers ...middleware.Handler) ([]*Route, error) {
	parts := strings.Split(methods, "|")
	if len(parts) == 0 {
		return nil, fmt.Errorf("%w: methods 不能为空", ErrInvalidRoute)
	}
	definitions := make([]routeDefinition, 0, len(parts))
	for _, method := range parts {
		method = strings.TrimSpace(method)
		if method == "" {
			return nil, fmt.Errorf("%w: methods 包含空项", ErrInvalidRoute)
		}
		definitions = append(definitions, g.newDefinition(method, path, handler, handlers))
	}
	return g.router.registerDefinitions(definitions)
}

func (g *Group) Redirect(path, target string, codes ...int) (*Route, error) {
	if strings.TrimSpace(target) == "" || strings.ContainsAny(target, "\r\n\x00") {
		return nil, fmt.Errorf("%w: 重定向目标非法", ErrInvalidRouteHandler)
	}
	statusCode := http.StatusFound
	if len(codes) > 1 {
		return nil, fmt.Errorf("%w: 重定向状态码只能提供一个", ErrInvalidRoute)
	}
	if len(codes) == 1 {
		statusCode = codes[0]
	}
	if !isRedirectStatus(statusCode) {
		return nil, fmt.Errorf("%w: 重定向状态码 %d 非法", ErrInvalidRoute, statusCode)
	}
	return g.Any(path, func(_ *context.Request) *context.Response {
		return context.NewResponse().Redirect(target, statusCode)
	})
}

// isRedirectStatus 只接受客户端重定向语义明确且仍在通用客户端中使用的状态码。
func isRedirectStatus(statusCode int) bool {
	switch statusCode {
	case http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusSeeOther,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

// Freeze 原子构建全部只读索引，并封闭后续注册和修改。
func (r *Router) Freeze() error {
	if r.frozen.Load() {
		return r.freezeErr
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.frozen.Load() {
		r.freezeErr = r.buildIndexesLocked()
		// 最后发布冻结状态，所有后续读者均可观察同一错误或完整的只读索引。
		r.frozen.Store(true)
	}
	return r.freezeErr
}

// buildIndexesLocked 只在首次冻结持有写锁期间构建索引和路由元数据。
func (r *Router) buildIndexesLocked() error {
	staticRoutes := make(map[string]map[string][]*Route)
	dynamicRoutes := make(map[string][]*Route)
	for _, registered := range r.routes {
		if registered.domain != "" {
			r.hasDomains = true
		}
		parts, optionalCount, err := parseRoutePath(registered.path)
		if err != nil {
			return err
		}
		if optionalCount > maxOptionalRouteSegments {
			return fmt.Errorf("%w: %s", ErrRouteTooComplex, registered.path)
		}
		registered.pathParts = parts
		if registered.ext == "" && r.defaultExtension != "" && !registered.jsonContract {
			registered.ext = r.defaultExtension
		}
		registered.literalExtension = registered.hasLiteralExtension(r.caseSensitive)
		if isStaticRouteParts(parts) {
			if _, ok := staticRoutes[registered.method]; !ok {
				staticRoutes[registered.method] = make(map[string][]*Route)
			}
			extension := registered.ext
			if registered.literalExtension {
				extension = ""
			}
			key := r.pathPartsKey(routePartsWithExtension(parts, extension))
			staticRoutes[registered.method][key] = append(staticRoutes[registered.method][key], registered)
			if extension != "" {
				// 前缀请求的后缀可位于未消费的末段，保留无后缀索引供匹配器验证。
				baseKey := r.pathPartsKey(routePartsWithExtension(parts, ""))
				staticRoutes[registered.method][baseKey] = append(staticRoutes[registered.method][baseKey], registered)
			}
			continue
		}
		dynamicRoutes[registered.method] = append(dynamicRoutes[registered.method], registered)
	}
	for method := range dynamicRoutes {
		sortRoutes(dynamicRoutes[method])
	}
	for _, miss := range r.missList {
		if miss == nil || miss.removed {
			continue
		}
		if miss.domain != "" {
			r.hasDomains = true
		}
		if miss.missPrefix != "" {
			parts, _, err := parseRoutePath(miss.missPrefix)
			if err != nil {
				return err
			}
			miss.missParts = parts
			for param, pattern := range miss.patterns {
				if !routeHasParam(miss.missPrefix, param) {
					continue
				}
				regex, compileErr := compileRoutePattern(param, pattern)
				if compileErr != nil {
					return compileErr
				}
				miss.compiled[param] = regex
			}
		}
	}
	r.staticRoutes = staticRoutes
	r.dynamicRoutes = dynamicRoutes
	r.dynamicIndex = buildRouteIndex(dynamicRoutes)
	return nil
}

// Routes 返回稳定的路由元数据快照。
func (r *Router) Routes() ([]RouteInfo, error) {
	if err := r.Freeze(); err != nil {
		return nil, err
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make([]RouteInfo, 0, len(r.routes))
	for _, registered := range r.routes {
		patterns := make(map[string]string, len(registered.patterns))
		for name, pattern := range registered.patterns {
			patterns[name] = pattern
		}
		result = append(result, RouteInfo{
			Method:            registered.method,
			Path:              registered.displayPath(),
			Handler:           registered.handler,
			Name:              registered.name,
			Domain:            registered.domain,
			Extension:         registered.ext,
			ExtensionRequired: registered.extensionRequired,
			Auto:              registered.auto,
			MiddlewareCount:   len(registered.middlewares),
			Patterns:          patterns,
		})
	}
	return result, nil
}

func (r *Router) registerDefinitions(definitions []routeDefinition) ([]*Route, error) {
	return r.registerDefinitionsWithCommit(definitions, nil)
}

func (r *Router) findDuplicateLocked(candidate, ignored *Route, candidates []*Route) *Route {
	for _, existing := range r.routes {
		if existing != ignored && r.sameRouteIdentity(existing, candidate) {
			return existing
		}
	}
	for _, existing := range candidates {
		if existing != candidate && existing != ignored && r.sameRouteIdentity(existing, candidate) {
			return existing
		}
	}
	return nil
}

func (r *Router) findBatchMutationDuplicateLocked(candidate *Route, mutating map[*Route]struct{}, candidates []*Route) *Route {
	for _, existing := range r.routes {
		if _, inBatch := mutating[existing]; inBatch {
			continue
		}
		if r.sameRouteIdentity(existing, candidate) {
			return existing
		}
	}
	for _, existing := range candidates {
		if existing != candidate && r.sameRouteIdentity(existing, candidate) {
			return existing
		}
	}
	return nil
}

func (r *Router) sameRouteIdentity(left, right *Route) bool {
	return sameRouteIdentityWithOptions(left, right, r == nil || r.caseSensitive, r != nil && r.removeSlash)
}

func sameRouteIdentityWithOptions(left, right *Route, caseSensitive, removeSlash bool) bool {
	if !removeSlash && left.trailingSlash != right.trailingSlash {
		return false
	}
	return left.method == right.method &&
		left.domain == right.domain &&
		left.ext == right.ext &&
		sameRoutePath(left.path, right.path, caseSensitive)
}

func sameRoutePath(leftPath, rightPath string, caseSensitive bool) bool {
	if leftPath == rightPath {
		return true
	}
	if caseSensitive {
		return false
	}
	leftParts := strings.Split(strings.Trim(leftPath, "/"), "/")
	rightParts := strings.Split(strings.Trim(rightPath, "/"), "/")
	if len(leftParts) != len(rightParts) {
		return false
	}
	for index := range leftParts {
		leftPart, rightPart := leftParts[index], rightParts[index]
		if strings.HasPrefix(leftPart, ":") || strings.HasPrefix(rightPart, ":") {
			if leftPart != rightPart {
				return false
			}
			continue
		}
		if routeLiteralFoldKey(leftPart) != routeLiteralFoldKey(rightPart) {
			return false
		}
	}
	return true
}
