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
		// HTTP/2 和 HTTP/3 用负数表示未知长度，零长度请求也可能持有正文流。
		// HTTP/1 的手工请求则可能未设置长度，仍按单请求上限预留。
		options.BodyBytes = maximum
		knownEmpty := raw.ContentLength == 0 && raw.ProtoAtLeast(2, 0)
		if (raw.ContentLength > 0 || knownEmpty) && len(raw.TransferEncoding) == 0 {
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
