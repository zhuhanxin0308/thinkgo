package framework

import (
	"github.com/zhuhanxin0308/thinkgo/v3/middleware"
	"github.com/zhuhanxin0308/thinkgo/v3/route"
)

// AddWithCommit 为接口契约提供显式错误入口，并保留门面当前的分组作用域。
// commit 在底层注册锁内执行，不能重新调用该路由器，失败时须保持关联状态不变。
func (r *Route) AddWithCommit(method, path string, handler route.HandlerFunc, commit func(route.RouteInfo) error, handlers ...middleware.Handler) (*route.Route, error) {
	if r == nil || r.router == nil {
		return nil, route.ErrInvalidRoute
	}
	var (
		registered *route.Route
		err        error
	)
	if group := r.currentScope(); group != nil {
		registered, err = group.AddWithCommit(method, path, handler, commit, handlers...)
	} else {
		registered, err = r.router.AddWithCommit(method, path, handler, commit, handlers...)
	}
	if err == nil && registered != nil {
		r.recordRoutes(registered)
	}
	return registered, err
}

// SupportsBatchFor 确认当前门面负责处理整批路由的分组和记录。
func (r *Route) SupportsBatchFor(target any) bool { return r != nil && target == r }

// AddBatchWithCommit 在当前分组中整批注册路由，仅在关联契约提交成功后记录路由。
func (r *Route) AddBatchWithCommit(batch []route.Registration, commit func([]route.RouteInfo) error, handlers ...middleware.Handler) ([]*route.Route, error) {
	if r == nil || r.router == nil {
		return nil, route.ErrInvalidRoute
	}
	add := r.router.AddBatchWithCommit
	if group := r.currentScope(); group != nil {
		add = group.AddBatchWithCommit
	}
	routes, err := add(batch, commit, handlers...)
	if err == nil {
		r.recordRoutes(routes...)
	}
	return routes, err
}
