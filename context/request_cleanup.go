package context

import (
	stdcontext "context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"sync"
	"sync/atomic"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/cleanup"
)

var (
	// ErrRequestCleaned 表示请求资源已清理，不能再次解析上传文件。
	ErrRequestCleaned = errors.New("请求资源已清理")
	// ErrInvalidRequestCleanupContext 表示请求清理收到 nil 上下文。
	ErrInvalidRequestCleanupContext = errors.New("请求清理上下文不能为空")
)

type requestResourceState struct {
	serviceMu         sync.Mutex
	serviceResolver   ServiceResolver
	serviceClosers    []io.Closer
	serviceIdleCloser IdleServiceScopeCloser
	serviceResolving  int
	serviceDrained    chan struct{}
	serviceClosed     bool

	formMu                 sync.Mutex
	cleanupOnce            sync.Once
	cleanupDone            chan struct{}
	cleanupStarted         atomic.Bool
	cleanupNeedsSupervisor atomic.Bool
	cleaned                bool
	cleanupErr             error
}

// CleanupRequiresSupervisor 返回请求是否可能持有需要收尾截止时间监督的资源。
func (r *Request) CleanupRequiresSupervisor() bool {
	if r == nil {
		return false
	}
	if !r.serviceMu.TryLock() {
		return true
	}
	defer r.serviceMu.Unlock()
	return r.serviceResolving != 0 || r.cleanupNeedsSupervisor.Load()
}

// StartCleanup 封闭新的服务解析、作用域绑定和表单解析，发起清理后立即返回。
// 已准入的解析回调可以调用此方法，其作用域将在所有回调退出后释放。
// 调用方可在回调外通过 Cleanup 或 CleanupContext 等待关闭结果。
func (r *Request) StartCleanup() {
	if r == nil {
		return
	}
	r.cleanupNeedsSupervisor.Store(true)
	if r.cleanupStarted.CompareAndSwap(false, true) {
		r.startCleanup(stdcontext.Background())
	}
}

// Cleanup 幂等释放 multipart 临时文件和请求作用域，并等待全部资源实际关闭。
// 清理会等待已准入的解析回调退出，回调内不能同步调用 Cleanup，应调用 StartCleanup。
func (r *Request) Cleanup() error {
	return r.CleanupContext(stdcontext.Background())
}

// CleanupContext 启动一次完整清理，并允许调用方按上下文停止等待。
// 清理本身不会被丢弃：不合作的旧 Closer 会留在受监督的后台任务中；监督任务
// 等它真实返回后才按逆序关闭下一项，后续 Cleanup 会等待全部资源实际结束。
func (r *Request) CleanupContext(ctx stdcontext.Context) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		return ErrInvalidRequestCleanupContext
	}
	r.startCleanup(ctx)
	done := r.cleanupDone
	if done == nil {
		return r.requestCleanupError()
	}
	select {
	case <-done:
		return r.requestCleanupError()
	case <-ctx.Done():
		select {
		case <-done:
			return r.requestCleanupError()
		default:
			return ctx.Err()
		}
	}
}

func (r *Request) startCleanup(ctx stdcontext.Context) {
	r.cleanupOnce.Do(func() {
		var idleErr error
		if r.cleanupStarted.Swap(true) {
			// StartCleanup 已先封闭准入，即使等待者先进入 Once，也要在后台独立归还。
			ctx = stdcontext.Background()
		} else {
			var idleClosed bool
			idleClosed, idleErr = r.cleanupIdleRequestScope()
			if idleClosed {
				r.formMu.Lock()
				r.cleanupErr = errors.Join(r.cleanupErr, idleErr)
				r.formMu.Unlock()
				return
			}
		}
		r.cleanupDone = make(chan struct{})
		go r.cleanupResources(ctx, r.cleanupDone, idleErr)
	})
}

// cleanupIdleRequestScope 为没有 multipart 临时文件且至多绑定一个空作用域的
// 普通请求提供同步零分配收尾；任何不确定情况都回退到完整有界清理。
func (r *Request) cleanupIdleRequestScope() (closed bool, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			closed = false
			err = fmt.Errorf("请求空闲作用域快速关闭 panic: %v", recovered)
		}
	}()
	if !r.formMu.TryLock() {
		return false, nil
	}
	defer r.formMu.Unlock()
	if r.raw != nil && r.raw.MultipartForm != nil {
		return false, nil
	}
	if !r.serviceMu.TryLock() {
		return false, nil
	}
	defer r.serviceMu.Unlock()
	if r.serviceResolving != 0 || len(r.serviceClosers) > 1 {
		return false, nil
	}
	if len(r.serviceClosers) == 1 {
		idleCloser := r.serviceIdleCloser
		if isNilServiceScopeDependency(idleCloser) ||
			!sameServiceScopeDependency(r.serviceClosers[0], idleCloser) {
			return false, nil
		}
		idleClosed, idleErr := idleCloser.CloseIfIdle()
		if !idleClosed {
			return false, idleErr
		}
		err = idleErr
	}
	r.cleaned = true
	r.serviceResolver = nil
	r.serviceClosers = nil
	r.serviceIdleCloser = nil
	r.serviceClosed = true
	return true, err
}

func (r *Request) cleanupResources(
	ctx stdcontext.Context,
	done chan struct{},
	initialErr error,
) {
	cleanupErr := initialErr
	defer func() {
		if recovered := recover(); recovered != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("请求资源清理 panic: %v", recovered))
		}
		r.formMu.Lock()
		r.cleanupErr = cleanupErr
		close(done)
		r.formMu.Unlock()
	}()

	multipartForm := r.detachMultipartFormForCleanup()
	serviceClosers := r.detachServiceClosersForCleanup()

	// 按登记顺序压入 defer，使所有关闭器在 Goexit 时仍按原来的逆序执行；
	// cleanupDone 的发布位于整条清理链之后，不会越过尚未结束的资源。
	for _, closer := range serviceClosers {
		defer cleanup.CloseContext(&cleanupErr, "请求作用域关闭", ctx, closer)
	}
	if multipartForm != nil {
		cleanupErr = errors.Join(cleanupErr, runRequestCleanupTask(multipartForm.RemoveAll))
	}
}

// detachMultipartFormForCleanup 在后台监督器内等待解析锁；defer 保证即使内部
// 状态访问 panic，顶层恢复前也不会遗留已持有的 formMu。
func (r *Request) detachMultipartFormForCleanup() *multipart.Form {
	r.formMu.Lock()
	defer r.formMu.Unlock()
	r.cleaned = true
	if r.raw == nil {
		return nil
	}
	multipartForm := r.raw.MultipartForm
	r.raw.MultipartForm = nil
	return multipartForm
}

// 入口已封闭，监督器接管关闭器并等已准入的解析退出；仅发生重叠时才分配通知通道。
func (r *Request) detachServiceClosersForCleanup() []io.Closer {
	r.serviceMu.Lock()
	serviceClosers := r.serviceClosers
	r.serviceResolver = nil
	r.serviceClosers = nil
	r.serviceIdleCloser = nil
	r.serviceClosed = true
	var drained chan struct{}
	if r.serviceResolving != 0 {
		drained = make(chan struct{})
		r.serviceDrained = drained
	}
	r.serviceMu.Unlock()
	if drained != nil {
		<-drained
	}
	return serviceClosers
}

func runRequestCleanupTask(task func() error) (taskErr error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			taskErr = fmt.Errorf("请求清理任务 panic: %v", recovered)
		}
	}()
	if task == nil {
		return nil
	}
	return task()
}

func (r *Request) requestCleanupError() error {
	r.formMu.Lock()
	defer r.formMu.Unlock()
	return r.cleanupErr
}
