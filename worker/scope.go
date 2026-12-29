package worker

import (
	"context"
	"fmt"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/queue"
	"github.com/zhuhanxin0308/thinkgo/v3/schedule"
)

// 所属应用随编译清单传递，执行前绑定一次，避免并发切换入口应用。
type scope struct {
	name   string
	app    *framework.App
	target any
}

func (s *scope) binding() *scope { return s }
func (s *scope) RequiresDatabase() bool {
	v, ok := s.target.(interface{ RequiresDatabase() bool })
	return ok && v.RequiresDatabase()
}
func (s *scope) withApp(ctx context.Context) context.Context {
	return context.WithValue(ctx, appKey{}, s.app)
}

type scopedJob struct {
	*scope
	schedule.Job
}

func InSchedule(name string, job schedule.Job) schedule.Job {
	return scopedJob{&scope{name: name, target: job}, job}
}
func (j scopedJob) Configure() {
	j.Job.Configure()
	t := j.ScheduleSpec()
	if authorize := t.Authorize; authorize != nil {
		t.Authorize = func(ctx context.Context, ex schedule.Execution) (bool, error) { return authorize(j.withApp(ctx), ex) }
	}
}
func (j scopedJob) Execute(ctx context.Context) error { return j.Job.Execute(j.withApp(ctx)) }

type scopedConsumer struct {
	*scope
	queue.ConsumerHandler
}

func InConsumer(name string, h queue.ConsumerHandler) queue.ConsumerHandler {
	return scopedConsumer{&scope{name: name, target: h}, h}
}
func (h scopedConsumer) Handle(ctx context.Context, t queue.Task) error {
	return h.ConsumerHandler.Handle(h.withApp(ctx), t)
}

type scopedWorker struct {
	*scope
	Worker
}

func InService(name string, w Worker) Worker         { return scopedWorker{&scope{name: name, target: w}, w} }
func (w scopedWorker) Run(ctx context.Context) error { return w.Worker.Run(w.withApp(ctx)) }

func (c *Command) bindApplications() error {
	var scopes []*scope
	add := func(item any) {
		if owned, ok := item.(interface{ binding() *scope }); ok {
			scopes = append(scopes, owned.binding())
		}
	}
	for _, job := range c.jobs {
		if !job.ScheduleSpec().Disabled {
			add(job)
		}
	}
	for _, h := range c.handlers {
		if !h.ConsumerSpec().Disabled {
			add(h)
		}
	}
	add(c.custom)
	if len(scopes) == 0 {
		if c.App != nil {
			c.owners = []*framework.App{c.App}
		}
		return nil
	}
	apps, err := c.App.BuildApplications()
	if err != nil {
		return err
	}
	initialized := map[string]bool{}
	for _, s := range scopes {
		a := apps[s.name]
		if a == nil {
			return fmt.Errorf("后台组件所属应用 %q 未注册", s.name)
		}
		if !initialized[s.name] {
			if !a.Initialized() {
				if err := a.Initialize(); err != nil {
					return fmt.Errorf("初始化应用 %q 失败: %w", s.name, err)
				}
			}
			if err := a.BootProviders(); err != nil {
				return fmt.Errorf("启动应用 %q 服务失败: %w", s.name, err)
			}
			initialized[s.name] = true
			c.owners = append(c.owners, a)
		}
		s.app = a
	}
	return nil
}
