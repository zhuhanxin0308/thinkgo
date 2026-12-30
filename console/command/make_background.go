package command

import (
	"fmt"
	"go/format"
	"strings"

	"github.com/zhuhanxin0308/thinkgo/v3/console"
)

// MakeBackground 复用生成器的应用选择、路径保护和自动发现事务。
type MakeBackground struct {
	console.Command
	Kind string
}

func (c *MakeBackground) Configure() {
	c.Signature = "make:" + c.Kind
	c.Description = "生成" + map[string]string{"worker": "队列消费者", "schedule": "定时任务", "process": "外部进程定义"}[c.Kind]
	c.AddArgument("name", "组件类型名称", true)
	addApplicationSelectionOption(&c.Command)
}

func (c *MakeBackground) Execute(input *console.Input, out *console.Output) error {
	target, err := normalizedGeneratorTarget(&c.Command, input, out, "")
	if err != nil {
		return err
	}
	name := target.name
	id := strings.ToLower(target.application + "-" + name)
	layer := c.Kind
	var source string
	switch c.Kind {
	case "schedule":
		source = fmt.Sprintf(`package schedule
import(
 "context"
 framework "github.com/zhuhanxin0308/thinkgo/v3"
 "github.com/zhuhanxin0308/thinkgo/v3/schedule"
 "github.com/zhuhanxin0308/thinkgo/v3/worker"
)

// %[1]s 每天 UTC 零点执行，业务处理器从当前应用容器解析。
type %[1]s struct{schedule.Task}
func(t *%[1]s)Configure(){
 t.Name=%[2]q
 t.Cron="0 0 * * *"
 t.WithoutOverlapping()
}
func(t *%[1]s)Execute(ctx context.Context)error{
 handler,err:=framework.ResolveServiceAs[interface{Execute(context.Context)error}](worker.App(ctx),framework.ServiceName(t.Name))
 if err!=nil{return err}
 return handler.Execute(ctx)
}
`, name, id)
	case "worker":
		layer = "queue"
		source = fmt.Sprintf(`package queue
import(
 "context"
 framework "github.com/zhuhanxin0308/thinkgo/v3"
 "github.com/zhuhanxin0308/thinkgo/v3/queue"
 "github.com/zhuhanxin0308/thinkgo/v3/worker"
)

// %[1]s 将任务交给容器中注册的同名处理器，处理失败交还队列策略决定是否重试。
type %[1]s struct{queue.Consumer}
func(c *%[1]s)Configure(){c.Name=%[2]q}
func(c *%[1]s)Handle(ctx context.Context,task queue.Task)error{
 handler,err:=framework.ResolveServiceAs[queue.Handler](worker.App(ctx),framework.ServiceName(c.Name))
 if err!=nil{return err}
 return handler.HandleTask(ctx,task)
}
`, name, id)
	case "process":
		source = fmt.Sprintf(`package process
import(
 "os"
 "github.com/zhuhanxin0308/thinkgo/v3/process"
)

// %[1]s 只在配置了可执行路径时启用，参数单独追加到 Command。
type %[1]s struct{process.External}
func(p *%[1]s)Configure(){
 p.Name=%[2]q
 path:=os.Getenv(%[3]q)
 p.Disabled=path==""
 p.Command=[]string{path}
}
`, name, id, "THINKGO_"+strings.ToUpper(strings.ReplaceAll(id, "-", "_"))+"_EXEC")
	default:
		return fmt.Errorf("未知组件类型 %q", c.Kind)
	}
	data, err := format.Source([]byte(source))
	if err != nil {
		return err
	}
	if err := writeAndRefreshGeneratedApplicationSource(c.App, target, layer, lowerGoFilename(name), data); err != nil {
		return err
	}
	out.Success(fmt.Sprintf("已生成 %s/%s", layer, name))
	return out.Err()
}
