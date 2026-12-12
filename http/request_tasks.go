package http

import (
	stdcontext "context"
	"errors"
	"net/http"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3"
	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

// acquireRequestTask 在任何业务执行和请求资源构造之前预约后台收尾容量。
func (h *Http) acquireRequestTask(raw *http.Request) (*framework.RequestTask, error) {
	capacity := h.srvConf.MaxOutstandingRequests
	if capacity <= 0 {
		capacity = defaultMaxOutstandingRequests
	}
	timeout := h.srvConf.ShutdownTimeout
	if timeout <= 0 {
		timeout = defaultRequestEndTimeout
	}
	options := framework.RequestTaskOptions{Capacity: capacity, ShutdownTimeout: timeout, BodyBudget: h.srvConf.MaxOutstandingBodyBytes}
	if options.BodyBudget <= 0 {
		options.BodyBudget = defaultMaxOutstandingBodyBytes
	}
	if raw != nil && raw.Body != nil && raw.Body != http.NoBody {
		maximum := h.srvConf.MaxBodyBytes
		if maximum <= 0 {
			maximum = fwcontext.DefaultMaxBodyBytes
		}
		// 有流但长度为零时也可能是未声明长度的嵌入式请求。单请求超限仍由原入口返回 413。
		options.BodyBytes = maximum
		if raw.ContentLength > 0 && len(raw.TransferEncoding) == 0 {
			options.BodyBytes = min(maximum, raw.ContentLength)
		}
	}
	if raw != nil && raw.URL != nil {
		path := raw.URL.Path
		if application, exists := resolvedApplication(raw); exists {
			path = application.RewrittenPath()
		}
		options.Operational = h.app.IsOperationalPath(path)
	}
	return h.app.AcquireRequestTaskWithOptions(options)
}

// waitApplicationRequestTasks 让监听宿主退出前等待已返回 ServeHTTP 的后台清理。
func (h *Http) waitApplicationRequestTasks() error {
	timeout := h.srvConf.ShutdownTimeout
	if timeout <= 0 {
		timeout = time.Second
	}
	ctx, cancel := stdcontext.WithTimeout(stdcontext.Background(), timeout)
	defer cancel()
	var waitErr error
	for _, handler := range h.applicationLifecycleHandlers() {
		if err := handler.app.WaitRequestTasks(ctx); err != nil {
			waitErr = errors.Join(waitErr, err)
		}
	}
	return waitErr
}
