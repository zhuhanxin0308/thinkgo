package http

import (
	stdcontext "context"
	"errors"
	"net/http"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3"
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
	if raw != nil && raw.URL != nil {
		path := raw.URL.Path
		if application, exists := resolvedApplication(raw); exists {
			path = application.RewrittenPath()
		}
		if h.app.IsOperationalPath(path) {
			return h.app.AcquireOperationalRequestTask(timeout)
		}
	}
	return h.app.AcquireRequestTask(capacity, timeout)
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
