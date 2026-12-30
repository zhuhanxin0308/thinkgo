package worker

import (
	"bytes"
	"context"
	"os"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/zhuhanxin0308/thinkgo/v3/console"
	"github.com/zhuhanxin0308/thinkgo/v3/process"
	"github.com/zhuhanxin0308/thinkgo/v3/queue"
	backend "github.com/zhuhanxin0308/thinkgo/v3/queue/asynq"
	"github.com/zhuhanxin0308/thinkgo/v3/schedule"
	"github.com/zhuhanxin0308/thinkgo/v3/testkit"
)

type sampleJob struct{ schedule.Task }

func (s *sampleJob) Configure()                    { s.Name = "sample"; s.EverySeconds(1) }
func (s *sampleJob) Execute(context.Context) error { return nil }

type exampleConsumer struct {
	queue.Consumer
	result chan string
}

func (c *exampleConsumer) Configure() { c.Name = "sample"; c.Concurrency = 2 }
func (c *exampleConsumer) Handle(_ context.Context, task queue.Task) error {
	c.result <- task.Type()
	return nil
}

type exampleExternal struct{ process.External }

func (e *exampleExternal) Configure() { e.Name = "example"; e.Command = []string{"example"} }

func TestAuto(t *testing.T) {
	jobs := Schedules(&sampleJob{})
	q := Consumers(&exampleConsumer{})
	ext := External(&exampleExternal{})
	for _, tc := range []struct {
		cmd      *Command
		name     string
		disabled bool
	}{
		{jobs, "schedule:work", false}, {q, "queue:work", false}, {ext, "process:example", false},
		{Schedules(), "schedule:work", true}, {Consumers(), "queue:work", true},
	} {
		tc.cmd.Configure()
		if tc.cmd.GetSignature() != tc.name {
			t.Fatal(tc.cmd.GetSignature())
		}
		spec, err := tc.cmd.Process(process.Config{}, "think")
		if err != nil || spec.Disabled != tc.disabled {
			t.Fatal(spec, err)
		}
	}
	for _, c := range []*Command{Schedules(&sampleJob{}, &sampleJob{}), Consumers(&exampleConsumer{}, &exampleConsumer{})} {
		c.Configure()
		if _, err := c.Process(process.Config{}, "think"); err == nil {
			t.Fatal("组件重名应拒绝启动")
		}
	}
}

type customWorker struct{ enabled bool }

func (c *customWorker) Enabled() bool          { return c.enabled }
func (c *customWorker) Name() string           { return "custom" }
func (c *customWorker) RequiresDatabase() bool { return true }
func (c *customWorker) Run(ctx context.Context) error {
	if App(ctx) == nil {
		return os.ErrInvalid
	}
	return nil
}

func TestManagedExecution(t *testing.T) {
	options := testkit.Options{Config: map[string]any{"process.schedule.mode": "cluster", "process.schedule.namespace": "test"}}
	t.Setenv("THINKGO_REDIS_URL", "invalid")
	app := testkit.New(t, options).App()
	var logs bytes.Buffer
	output := console.NewOutputWithWriters(&logs, &logs, false)
	execute := func(c *Command, ctx context.Context) error {
		c.Configure()
		c.SetApp(app)
		return c.Execute(console.NewInputContext(ctx), output)
	}
	custom := Service(&customWorker{enabled: true})
	custom.Configure()
	spec, err := custom.Process(process.Config{}, "think")
	if err != nil || !custom.RequiresDatabase() || spec.Disabled || spec.Name != "worker:custom" {
		t.Fatal(spec, err)
	}
	if len(Providers([]console.ICommand{custom, &console.Command{}})) != 1 {
		t.Fatal("普通命令被托管")
	}
	if err := execute(custom, t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := execute(Service(&customWorker{}), t.Context()); err == nil {
		t.Fatal("执行了禁用的 Worker")
	}
	if err := execute(Schedules(), t.Context()); err == nil {
		t.Fatal("尝试执行空计划")
	}
	if err := execute(Consumers(), t.Context()); err == nil {
		t.Fatal("尝试运行空队列")
	}
	if err := execute(Consumers(&exampleConsumer{}), t.Context()); err == nil {
		t.Fatal("接受无效 Redis 配置")
	}
	srv := miniredis.RunT(t)
	t.Setenv("THINKGO_REDIS_URL", "redis://"+srv.Addr())
	// 初始化时框架会固定环境快照，使用新宿主读取新地址。
	app = testkit.New(t, options).App()
	c := Schedules(&sampleJob{})
	if c.RequiresDatabase() {
		t.Fatal("不应要求数据库")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 1600*time.Millisecond)
	defer cancel()
	if err := execute(c, ctx); err != nil {
		t.Fatal(err)
	}
	if logs.Len() == 0 || c.scheduler.Cluster == nil {
		t.Fatal("未通过应用配置启动集群调度器", logs.String())
	}
}

func TestConsumeRedis(t *testing.T) {
	srv := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: srv.Addr()})
	defer client.Close()
	producer, err := backend.NewProducerFromRedisClient(client)
	if err != nil {
		t.Fatal(err)
	}
	defer producer.Close()
	c := &exampleConsumer{result: make(chan string, 1)}
	command := Consumers(c)
	command.Configure()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- command.consume(ctx, client, process.Config{}) }()
	task, err := queue.NewTask("sample", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := producer.Enqueue(ctx, task, queue.EnqueueOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case value := <-c.result:
		if value != "sample" {
			t.Fatal(value)
		}
	case err := <-done:
		t.Fatal("消费者提前退出", err)
	case <-time.After(5 * time.Second):
		t.Fatal("未消费任务")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
