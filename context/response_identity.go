package context

import "github.com/zhuhanxin0308/thinkgo/v3/internal/responseend"

// ResponseIdentity 是 Response 在框架生命周期内保持稳定的不可变身份。
// Response 值被复制时会继续共享同一身份，HTTP 宿主因此不依赖对象地址追踪请求清理状态。
type ResponseIdentity struct {
	end responseend.Slot
}

// Identity 返回当前响应的稳定身份。
// 框架构造器会提前创建身份；零值 Response 则在首次进入宿主生命周期时补建。
func (r *Response) Identity() *ResponseIdentity {
	if r == nil {
		return nil
	}
	if r.identity == nil {
		r.identity = &ResponseIdentity{}
	}
	return r.identity
}

// WithFreshIdentity 返回一个携带独立生命周期身份的响应副本。
// HTTP 宿主用于把同一个业务响应模板交付给不同请求；内容与普通值副本共享。
func (r *Response) WithFreshIdentity() *Response {
	if r == nil {
		return nil
	}
	result := *r
	result.identity = &ResponseIdentity{}
	return &result
}

// BindTerminalState is the internal HTTP host boundary for delivery without a registry.
func (id *ResponseIdentity) BindTerminalState(key *responseend.Key, state any) {
	id.end.Bind(key, state)
}

// TakeTerminalState detaches a terminal state exactly once from its originating host.
func (id *ResponseIdentity) TakeTerminalState(key *responseend.Key) any { return id.end.Take(key) }
