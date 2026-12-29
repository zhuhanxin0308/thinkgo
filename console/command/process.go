package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zhuhanxin0308/thinkgo/v3/config"
	"github.com/zhuhanxin0308/thinkgo/v3/console"
	"github.com/zhuhanxin0308/thinkgo/v3/process"
	"github.com/zhuhanxin0308/thinkgo/v3/worker"
)

type providerKey struct{}

// WithProcesses 由命令宿主传递本次编译的可托管组件，避免进程级全局注册。
func WithProcesses(ctx context.Context, commands []console.ICommand) context.Context {
	return context.WithValue(ctx, providerKey{}, worker.Providers(commands))
}

type processOutput struct{ output *console.Output }

func (p processOutput) Write(b []byte) (int, error) {
	p.output.WritelnEscaped(strings.TrimRight(string(b), "\r\n"))
	return len(b), p.output.Err()
}

func processConfiguration(root string) (process.Config, error) {
	path := filepath.Join(root, "config", "process.json")
	configuration := config.NewConfig()
	err := configuration.Load(path, "process")
	if errors.Is(err, os.ErrNotExist) {
		return process.ParseConfig(nil)
	}
	if err != nil {
		return process.Config{}, err
	}
	return process.ParseConfig(configuration.Get("process"))
}

func processPlan(ctx context.Context, root, exe string, httpArgs []string) ([]process.Spec, error) {
	providers, _ := ctx.Value(providerKey{}).([]process.Provider)
	cfg, err := processConfiguration(root)
	if err != nil {
		return nil, err
	}
	var specs []process.Spec
	if httpArgs != nil {
		specs = append(specs, process.Spec{Name: process.HTTP, Managed: true, Command: append([]string{exe, "run", "--http-only"}, httpArgs...)})
	}
	for _, p := range providers {
		spec, err := p.Process(cfg, exe)
		if err != nil {
			return nil, err
		}
		if spec.Name == process.HTTP {
			return nil, errors.New("http 是保留进程名称")
		}
		specs = append(specs, spec)
	}
	return cfg.Configure(specs)
}

func supervise(ctx context.Context, root string, args []string, out *console.Output) (bool, error) {
	exe, err := os.Executable()
	if err != nil {
		return false, err
	}
	plan := func() ([]process.Spec, error) { return processPlan(ctx, root, exe, args) }
	specs, err := plan()
	if err != nil {
		return false, err
	}
	if args != nil && len(specs) == 1 && specs[0].Name == process.HTTP {
		return false, nil
	}
	if len(specs) == 0 {
		return false, errors.New("没有启用的后台进程")
	}
	m, err := process.NewManager(root, specs, processOutput{out})
	if err != nil {
		return false, err
	}
	m.Reload = plan
	return true, m.Run(ctx)
}

type ProcessControl struct {
	console.Command
	Action string
}

func (c *ProcessControl) Configure() {
	c.Signature = "process:" + c.Action
	c.Description = map[string]string{"start": "启动项目后台进程或恢复指定实例", "status": "查询本机进程状态", "stop": "停止指定实例或整组服务", "restart": "重启指定实例", "logs": "读取指定实例最近的输出", "reload": "重新读取进程配置并应用差异"}[c.Action]
	if c.Action != "reload" {
		c.AddArgument("name", "进程实例名称", c.Action == "logs" || c.Action == "restart")
	}
	c.AddBoolOption("json", "", "以 JSON 输出")
}
func (c *ProcessControl) Execute(input *console.Input, out *console.Output) error {
	name := input.GetArgument(0)
	if c.Action == "start" && name == "" {
		_, err := supervise(input.Context(), c.App.GetRootPath(), nil, out)
		return err
	}
	reply, err := process.Control(c.App.GetRootPath(), c.Action, name)
	if err != nil {
		return err
	}
	if input.GetOption("json") == "true" {
		data, err := json.Marshal(reply)
		if err != nil {
			return err
		}
		out.Writeln(string(data))
		return out.Err()
	}
	switch c.Action {
	case "logs":
		out.WritelnEscaped(reply.Logs)
	case "status":
		out.Writeln("名称\tPID\t状态\t就绪\t重启次数\t最近退出")
		for _, s := range reply.Processes {
			out.Writeln(fmt.Sprintf("%s\t%d\t%s\t%t\t%d\t%q", s.Name, s.PID, s.State, s.Ready, s.Restarts, s.LastExit))
		}
	default:
		out.Success("管理指令已接收")
	}
	return out.Err()
}
