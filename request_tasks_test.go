package framework

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestRequestTasksBoundAdmissionAndCloseRetry 验证积压上限、关闭超时和重试时的依赖存活边界。
func TestRequestTasksBoundAdmissionAndCloseRetry(t *testing.T) {
	app := &App{}
	task, err := app.AcquireRequestTask(1, 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = app.AcquireRequestTask(1, time.Second); !errors.Is(err, ErrRequestTaskCapacity) {
		t.Fatalf("满载必须拒绝新任务: %v", err)
	}
	if err = app.Close(); !errors.Is(err, ErrRequestTasksPending) {
		t.Fatalf("未完成任务必须阻止关闭依赖: %v", err)
	}
	if app.State() == ApplicationStateClosed {
		t.Fatal("任务仍在使用依赖时不能标记关闭")
	}
	if _, err = app.AcquireRequestTask(1, time.Second); !errors.Is(err, ErrApplicationClosed) {
		t.Fatalf("开始停机后不得再接受任务: %v", err)
	}
	task.Release()
	task.Release()
	if err = app.Close(); err != nil {
		t.Fatalf("任务结束后关闭必须可以重试: %v", err)
	}
	snapshot := app.RequestTaskSnapshot()
	if snapshot.Active != 0 || snapshot.Completed != 1 || snapshot.Rejected != 2 || snapshot.ShutdownTimeouts != 1 {
		t.Fatalf("任务观测计数错误: %+v", snapshot)
	}
}

// TestWaitRequestTasksRespectsContextAndDoesNotCloseAdmission 验证运行期排空屏障不改变服务接收状态。
func TestWaitRequestTasksRespectsContextAndDoesNotCloseAdmission(t *testing.T) {
	app := &App{}
	task, err := app.AcquireRequestTask(2, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err = app.WaitRequestTasks(ctx); !errors.Is(err, ErrRequestTasksPending) || !errors.Is(err, context.Canceled) {
		t.Fatalf("等待必须保留上下文错误: %v", err)
	}
	second, err := app.AcquireRequestTask(2, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	task.Release()
	second.Release()
	if err = app.WaitRequestTasks(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err = app.AcquireRequestTask(0, time.Second); err == nil {
		t.Fatal("非法容量必须被拒绝")
	}
}

type requestGenerationContext struct {
	context.Context
	beforeDone func()
}

func (ctx requestGenerationContext) Done() <-chan struct{} {
	ctx.beforeDone()
	return ctx.Context.Done()
}

func TestWaitRequestTasksSettlesCapturedGeneration(t *testing.T) {
	for _, scenario := range []string{"idle", "next-generation"} {
		t.Run(scenario, func(t *testing.T) {
			// 每轮都在 select 选择前让两个信号就绪，反复验证两种选择得到同一业务结果。
			const trials = 64
			for range trials {
				app := &App{}
				task, err := app.AcquireRequestTask(1, time.Second)
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				var next *RequestTask
				wait := requestGenerationContext{ctx, sync.OnceFunc(func() {
					// Done 在等待者取得本代信号后求值，先真实归还，再取消等待。
					task.Release()
					if scenario == "next-generation" {
						next, err = app.AcquireOperationalRequestTask(time.Second)
						if err != nil {
							t.Fatal(err)
						}
					}
					cancel()
					if next != nil {
						// 新等待者捕获下一代，仍须同时报告未完成任务和取消原因。
						if err := app.WaitRequestTasks(ctx); !errors.Is(err, ErrRequestTasksPending) || !errors.Is(err, context.Canceled) {
							t.Fatalf("下一代等待未保留在途状态：%v", err)
						}
					}
				})}
				waitErr := app.WaitRequestTasks(wait)
				cancel()
				next.Release()
				if waitErr != nil {
					t.Fatalf("已排空的旧等待代返回错误：%v", waitErr)
				}
			}
		})
	}
}

// TestOwnedApplicationTasksProtectRootClose 验证子应用遗留任务不会耗尽根应用的关闭重试机会。
func TestOwnedApplicationTasksProtectRootClose(t *testing.T) {
	child := &App{}
	root := &App{applicationCatalog: &applicationCatalog{
		names: []string{"child"}, applications: map[string]*App{"child": child},
	}}
	task, err := child.AcquireRequestTask(1, 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer task.Release()
	if err := root.Close(); !errors.Is(err, ErrRequestTasksPending) {
		t.Fatalf("子应用收尾必须阻止根应用关闭: %v", err)
	}
	if root.State() == ApplicationStateClosed || child.State() == ApplicationStateClosed {
		t.Fatal("应用集合排空失败时必须保留全部依赖")
	}
	task.Release()
	if err := root.Close(); err != nil {
		t.Fatalf("子应用完成后整个应用集合必须能重新关闭: %v", err)
	}
	if root.State() != ApplicationStateClosed || child.State() != ApplicationStateClosed {
		t.Fatal("重试必须关闭根应用和子应用")
	}
}

// TestClosedApplicationCannotBuildUnbuiltCatalog 验证停机快照之后不能首次构造一批新的子应用。
func TestClosedApplicationCannotBuildUnbuiltCatalog(t *testing.T) {
	root := NewConsoleAppUninitialized(t.TempDir())
	if err := os.MkdirAll(filepath.Join(root.BasePath, "app", "index"), 0o755); err != nil {
		t.Fatal(err)
	}
	loader := func(*App) error { return nil }
	if err := root.RegisterApplications(loader, ApplicationDefinition{Name: "index", Register: loader}); err != nil {
		t.Fatal(err)
	}
	if err := root.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := root.BuildApplications(); !errors.Is(err, ErrApplicationClosed) {
		t.Fatalf("停机后未构造的应用目录必须已经封闭: %v", err)
	}
}

// TestCloseTimeoutClosesApplicationRegistration 验证保留依赖的重试窗口不会重新接受应用清单。
func TestCloseTimeoutClosesApplicationRegistration(t *testing.T) {
	root := NewConsoleAppUninitialized(t.TempDir())
	task, err := root.AcquireRequestTask(1, 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer task.Release()
	if err := root.Close(); !errors.Is(err, ErrRequestTasksPending) {
		t.Fatal(err)
	}
	loader := func(*App) error { return nil }
	if err := root.RegisterApplications(loader, ApplicationDefinition{Name: "index", Register: loader}); !errors.Is(err, ErrApplicationRegistrationClosed) {
		t.Fatalf("排空开始后不得注册新的应用目录: %v", err)
	}
	task.Release()
	if err := root.Close(); err != nil {
		t.Fatal(err)
	}
}

// 多个 HTTP 宿主共享应用容量，旧句柄的副本不能归还另一个请求的字节。
func TestRequestBodyAdmission(t *testing.T) {
	app := &App{}
	const budget int64 = 32
	options := RequestTaskOptions{Capacity: 64, ShutdownTimeout: time.Second, BodyBytes: budget, BodyBudget: budget}
	held, err := app.AcquireRequestTaskWithOptions(options)
	if err != nil {
		t.Fatal(err)
	}
	duplicate := *held
	options.BodyBytes = 1
	options.Operational = true
	if _, err := app.AcquireRequestTaskWithOptions(options); !errors.Is(err, ErrRequestTaskCapacity) {
		t.Fatalf("运维槽位绕过了请求体预算: %v", err)
	}
	options.BodyBytes = 0
	health, err := app.AcquireRequestTaskWithOptions(options)
	if err != nil {
		t.Fatal(err)
	}
	health.Release()
	held.Release()
	options.Operational = false
	options.BodyBytes = 1
	var wg sync.WaitGroup
	accepted := make(chan *RequestTask, options.Capacity)
	for range options.Capacity {
		wg.Go(func() {
			task, err := app.AcquireRequestTaskWithOptions(options)
			if err == nil {
				accepted <- task
			} else if !errors.Is(err, ErrRequestTaskCapacity) {
				t.Errorf("错误的拒绝原因: %v", err)
			}
		})
	}
	wg.Wait()
	close(accepted)
	duplicate.Release()
	if got := app.RequestTaskSnapshot(); got.ReservedBodyBytes != budget || got.Active != int(budget) || len(accepted) != int(budget) || got.Rejected != uint64(options.Capacity)-uint64(budget)+1 {
		t.Fatalf("并发准入记账错误: %+v", got)
	}
	for task := range accepted {
		task.Release()
	}
	if got := app.RequestTaskSnapshot(); got.ReservedBodyBytes != 0 || got.Active != 0 {
		t.Fatalf("收尾后预算未归零: %+v", got)
	}
	options.BodyBytes = -1
	if _, err := app.AcquireRequestTaskWithOptions(options); err == nil {
		t.Fatal("不得通过负数增加可用预算")
	}
	options.BodyBytes = 1
	options.BodyBudget = 0
	if _, err := app.AcquireRequestTaskWithOptions(options); !errors.Is(err, ErrRequestTaskCapacity) {
		t.Fatal("没有预算不能预留字节")
	}
}
