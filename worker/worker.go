// Package worker 将定时任务、队列消费者和外部程序接入控制台与通用进程管理器。
package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	framework "github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/console"
	"github.com/zhuhanxin0308/thinkgo/v3/process"
	"github.com/zhuhanxin0308/thinkgo/v3/queue"
	backend "github.com/zhuhanxin0308/thinkgo/v3/queue/asynq"
	"github.com/zhuhanxin0308/thinkgo/v3/schedule"
)

const (
	defaultConcurrency = 10                     // 单个队列进程默认并发上限。
	queuePoll          = 500 * time.Millisecond // 空闲时拉取队列间隔。
	queueShutdown      = 25 * time.Second       // 为外层默认停止时限预留五秒退出时间。
	maxConcurrency     = 1024                   // 与 Asynq 适配器的并发上限一致。
)

// Worker 是应用自定义的常驻执行单元，业务方可实现自己的队列或轮询逻辑。
type Worker interface {
	Name() string
	Enabled() bool
	Run(context.Context) error
}

// Cooperative 由自定义 Worker 主动实现。构造阶段只准备资源，收到激活通知后才领取工作。
type Cooperative interface {
	Worker
	Lifecycle(context.Context) (process.Lifecycle, error)
}

func (c *Command) cooperative() (Cooperative, *scope) {
	item := c.custom
	var owner *scope
	if w, ok := item.(scopedWorker); ok {
		owner, item = w.scope, w.Worker
	}
	worker, _ := item.(Cooperative)
	return worker, owner
}

// Providers 是运行时启动计划的唯一入口。CLI 在生成清单之前就具备内置 Worker 的依赖，
// 使下游项目按只读方式编译新增组件时无需隐式改写模块文件。
func Providers(commands []console.ICommand) []process.Provider {
	var providers []process.Provider
	for _, cmd := range commands {
		if provider, ok := cmd.(process.Provider); ok {
			providers = append(providers, provider)
		}
	}
	return providers
}

type Command struct {
	console.Command
	once      sync.Once
	jobs      []schedule.Job
	handlers  []queue.ConsumerHandler
	external  process.Definition
	custom    Worker
	scheduler *schedule.Scheduler
	router    *queue.Router
	queues    map[string]int
	stats     counters
	owners    []*framework.App
	initErr   error
}

func Schedules(jobs ...schedule.Job) *Command {
	return &Command{jobs: jobs, Command: console.Command{Signature: process.Schedule}}
}
func Consumers(items ...queue.ConsumerHandler) *Command {
	return &Command{handlers: items, Command: console.Command{Signature: process.Queue}}
}
func External(item process.Definition) *Command { return &Command{external: item} }
func Service(item Worker) *Command              { return &Command{custom: item} }

func (c *Command) Configure() {
	c.once.Do(func() {
		switch c.Signature {
		case process.Schedule:
			c.Description = "执行已注册的定时任务"
			c.scheduler, c.initErr = schedule.New(c.jobs...)
		case process.Queue:
			c.Description = "消费应用注册的队列任务"
			c.initErr = c.registerConsumers()
		default:
			if c.external != nil {
				c.external.Configure()
				c.Signature = "process:" + c.external.ProcessSpec().Name
				c.Description = "运行外部常驻进程"
			} else {
				c.Signature = "worker:" + c.custom.Name()
				c.Description = "运行应用常驻 Worker"
			}
		}
	})
}

func (c *Command) RequiresDatabase() bool {
	needs := func(target any) bool {
		v, ok := target.(interface{ RequiresDatabase() bool })
		return ok && v.RequiresDatabase()
	}
	for _, j := range c.jobs {
		if needs(j) {
			return true
		}
	}
	for _, h := range c.handlers {
		if needs(h) {
			return true
		}
	}
	return needs(c.custom)
}

// Process 只解析声明，不启动服务或连接 Redis。独立命令不受自动启动选项限制。
func (c *Command) Process(cfg process.Config, exe string) (process.Spec, error) {
	c.Configure()
	if c.initErr != nil {
		return process.Spec{}, c.initErr
	}
	spec := process.Spec{Name: c.Signature, Command: []string{exe, c.Signature}, Managed: true}
	switch c.Signature {
	case process.Schedule:
		spec.Handoff = true
		spec.Disabled = c.scheduler.Count() == 0 || cfg.Schedule.Enabled == "false"
		spec.Revision = fmt.Sprintf("%s/%s/%s/%d", cfg.Schedule.Mode, cfg.Schedule.Namespace, cfg.RedisEnv, cfg.Schedule.Concurrency)
	case process.Queue:
		spec.Handoff = true
		spec.Disabled = len(c.queues) == 0 || cfg.Queue.Enabled == "false"
		spec.Revision = fmt.Sprintf("%s/%d", cfg.RedisEnv, cfg.Queue.Concurrency)
	default:
		if c.external != nil {
			return *c.external.ProcessSpec(), nil
		}
		spec.Disabled = !c.custom.Enabled()
		w, _ := c.cooperative()
		spec.Handoff = w != nil
	}
	return spec, nil
}

type appKey struct{}

// App 从任务上下文取得当前命令进程装配的应用。
func App(ctx context.Context) *framework.App {
	app, _ := ctx.Value(appKey{}).(*framework.App)
	return app
}

func (c *Command) Execute(input *console.Input, output *console.Output) error {
	if c.initErr != nil {
		return c.initErr
	}
	cfg, err := process.ParseConfig(c.App.Config().Get("process"))
	if err != nil {
		return err
	}
	ctx := context.WithValue(input.Context(), appKey{}, c.App)
	if err := c.bindApplications(); err != nil {
		return err
	}
	switch {
	case c.external != nil:
		return process.Run(ctx, c.App.GetRootPath(), *c.external.ProcessSpec(), os.Stdout)
	case c.custom != nil:
		if !c.custom.Enabled() {
			return errors.New("Worker 已停用")
		}
		if w, owner := c.cooperative(); w != nil {
			if owner != nil {
				ctx = owner.withApp(ctx)
			}
			l, err := w.Lifecycle(ctx)
			if err != nil {
				return err
			}
			if check := l.Check; check != nil {
				l.Check = func(probe context.Context) error {
					if err := c.check(probe, nil); err != nil {
						return err
					}
					return check(probe)
				}
			}
			return process.Serve(ctx, l)
		}
		return c.custom.Run(ctx)
	}
	if c.scheduler != nil && c.scheduler.Count() == 0 || c.router != nil && len(c.queues) == 0 {
		return errors.New("没有启用的任务")
	}
	var client *redis.Client
	if c.router != nil || cfg.Schedule.Mode == process.ClusterMode {
		opts, err := redis.ParseURL(c.App.Env().Get(cfg.RedisEnv))
		if err != nil {
			return fmt.Errorf("请配置有效的 Redis 地址环境变量 %s", cfg.RedisEnv)
		}
		opts.ContextTimeoutEnabled = true
		client = redis.NewClient(opts)
		defer client.Close()
	}
	if c.router != nil {
		return c.consume(ctx, client, cfg)
	}
	if client != nil {
		c.scheduler.Cluster, err = schedule.NewCluster(client, cfg.Schedule.Namespace)
		if err != nil {
			return err
		}
	} else {
		c.scheduler.Lock = func(name string) (func(), error) {
			return process.TryLock(c.App.GetRootPath(), name)
		}
	}
	c.scheduler.Concurrency = cfg.Schedule.Concurrency
	c.scheduler.Started = c.stats.start
	c.scheduler.Report = func(result schedule.Result) {
		if result.Skipped != "" {
			output.Warning(fmt.Sprintf("定时任务 %s 已跳过，时间槽 %d，原因 %s", result.Name, result.ScheduledAt, result.Skipped))
			return
		}
		if result.Started {
			c.stats.finish(result.Err)
		}
		if result.Err != nil {
			output.Error(fmt.Sprintf("定时任务 %s 失败: %v", result.Name, result.Err))
			return
		}
		output.Info(fmt.Sprintf("定时任务 %s 完成，用时 %s", result.Name, result.Duration))
	}
	return process.Serve(ctx, process.Lifecycle{
		Live: c.scheduler.Check,
		Check: func(probe context.Context) error {
			if client != nil {
				return c.check(probe, client)
			}
			return c.check(probe, nil)
		},
		Activate: func() error { return c.scheduler.Resume(ctx) },
		Pause:    c.scheduler.Pause, Drain: c.scheduler.Wait, Stats: c.stats.snapshot,
	})
}

func (c *Command) registerConsumers() error {
	c.router = queue.NewRouter()
	c.queues = map[string]int{}
	for _, h := range c.handlers {
		h.Configure()
		spec := *h.ConsumerSpec()
		if spec.Disabled {
			continue
		}
		if spec.Concurrency < 0 || spec.Concurrency > maxConcurrency {
			return errors.New("消费者并发度无效")
		}
		options := queue.EnqueueOptions{Queue: spec.Queue}
		if err := options.Validate(time.Now()); err != nil {
			return err
		}
		if spec.Queue == "" {
			spec.Queue = queue.DefaultQueueName
		}
		c.queues[spec.Queue] = 1
		var slots chan struct{}
		if spec.Concurrency != 0 {
			slots = make(chan struct{}, spec.Concurrency)
		}
		err := c.router.Register(spec.Name, queue.HandlerFunc(func(ctx context.Context, t queue.Task) (err error) {
			c.stats.start()
			defer func() {
				if v := recover(); v != nil {
					c.stats.finish(errors.New("队列任务发生 panic"))
					panic(v)
				}
				c.stats.finish(err)
			}()
			if slots != nil {
				select {
				case slots <- struct{}{}:
					defer func() { <-slots }()
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return h.Handle(context.WithValue(ctx, appKey{}, c.App), t)
		}))
		if err != nil {
			return err
		}
	}
	c.router.Freeze()
	return nil
}

func (c *Command) consume(ctx context.Context, client redis.UniversalClient, cfg process.Config) error {
	l, err := c.queueLifecycle(client, cfg)
	if err != nil {
		return err
	}
	return process.Serve(ctx, l)
}

func (c *Command) queueLifecycle(client redis.UniversalClient, cfg process.Config) (process.Lifecycle, error) {
	concurrency := cfg.Queue.Concurrency
	if concurrency == 0 {
		concurrency = defaultConcurrency
	}
	build := func() (*backend.Worker, error) {
		return backend.NewWorkerFromRedisClient(client, backend.WorkerConfig{Concurrency: concurrency, Queues: c.queues, ShutdownTimeout: queueShutdown, TaskCheckInterval: queuePoll, DrainOnShutdown: true})
	}
	w, err := build()
	if err != nil {
		return process.Lifecycle{}, err
	}
	var retired sync.WaitGroup
	return process.Lifecycle{
		Check: func(ctx context.Context) error { return c.check(ctx, client) },
		Activate: func() error {
			if w == nil {
				w, err = build()
				if err != nil {
					return err
				}
			}
			return w.Start(c.router)
		},
		Pause: func() error {
			if w != nil {
				current := w
				current.Pause()
				w = nil
				retired.Go(func() { _ = current.Shutdown() })
			}
			return nil
		},
		Drain: func() error { retired.Wait(); return nil },
		Stats: c.stats.snapshot,
	}, nil
}
