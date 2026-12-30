package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/config"
	"github.com/zhuhanxin0308/thinkgo/v3/console"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/release"
	"github.com/zhuhanxin0308/thinkgo/v3/log"
	"github.com/zhuhanxin0308/thinkgo/v3/log/driver"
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
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return process.Config{}, err
	}
	cfg, err := process.ParseConfig(configuration.Get("process"))
	_, pinned := os.LookupEnv(release.KeyEnv)
	cfg.Production = cfg.Production || pinned
	return cfg, err
}

func processPlan(ctx context.Context, root string, original, selected workerBuild, httpArgs []string, probe process.Probe) ([]process.Spec, error) {
	providers, _ := ctx.Value(providerKey{}).([]process.Provider)
	cfg, err := processConfiguration(root)
	if err != nil {
		return nil, err
	}
	if cfg.Production != original.signed {
		return nil, errors.New("变更部署模式必须重新启动管理器")
	}
	// 生产环境首次启动和后续版本都由受限宿主解析，管理器的完整环境不能决定角色开关。
	useCatalog := selected.signed || selected != original
	ctx, cancel := context.WithTimeout(ctx, catalogTimeout)
	defer cancel()
	var specs []process.Spec
	retained := map[string]bool{}
	if httpArgs != nil {
		specs = append(specs, process.Spec{Name: process.HTTP, Managed: true, Drain: slices.Contains(httpArgs, "--no-reload"), Readiness: probe, BuildID: original.id, Command: append([]string{original.path, "run", "--http-only"}, httpArgs...)})
	}
	for i, p := range providers {
		w, compiled := p.(*worker.Command)
		var role string
		if original.signed && compiled {
			role = workerRole(w)
		}
		var spec process.Spec
		if role != "" {
			if selected == original || !strings.HasPrefix(role, servicePrefix) {
				continue
			}
			// 只向原制品查询自定义 Worker。普通 Worker 不支持交接，启停决定也要来自原版。
			spec, err = original.resolveWorker(ctx, root, cfg, workerEntry{Name: role, Index: &i})
		} else {
			spec, err = p.Process(cfg, original.path)
		}
		if err != nil {
			return nil, err
		}
		if spec.Name == process.HTTP {
			return nil, errors.New("http 是保留进程名称")
		}
		if useCatalog && compiled && spec.Managed && spec.Handoff {
			continue
		}
		retained[spec.Name] = true
		if spec.Managed {
			spec.BuildID = original.id
		}
		specs = append(specs, spec)
	}
	if useCatalog {
		newSpecs, err := selected.catalog(ctx, root, cfg)
		if err != nil {
			return nil, err
		}
		for _, entry := range newSpecs {
			if entry.Handoff || selected == original && entry.Managed {
				specs = append(specs, entry)
				continue
			}
			if !retained[entry.Name] && !entry.Disabled {
				return nil, fmt.Errorf("进程 %q 无法安全接管，保留原版，请单独安排启动", entry.Name)
			}
		}
	}
	if original.signed {
		for i := range specs {
			s := &specs[i]
			if s.Managed && len(s.Command) > 0 && (s.Command[0] == original.path || s.Command[0] == selected.path) {
				s.Digest = s.BuildID
			}
		}
	}
	return cfg.Configure(specs)
}

func supervise(ctx context.Context, root string, args []string, out *console.Output, probe process.Probe) (bool, error) {
	exe, err := os.Executable()
	if err != nil {
		return false, err
	}
	original, err := identifyBuild(exe)
	if err != nil {
		return false, err
	}
	cfg, err := processConfiguration(root)
	if err != nil {
		return false, err
	}
	original.signed = cfg.Production
	if original.signed {
		if err := release.Verify(filepath.Join(root, "runtime", "thinkgo"), release.Current, original.id); err != nil {
			return false, err
		}
	}
	specs, err := processPlan(ctx, root, original, original, args, probe)
	if err != nil {
		return false, err
	}
	if len(specs) == 0 {
		return false, errors.New("没有启用的后台进程")
	}
	m, err := process.NewManager(root, specs, processOutput{out})
	if err != nil {
		return false, err
	}
	defer installUpgrades(m, ctx, root, original, args, probe)()
	audit := driver.NewFile(filepath.Join(root, "runtime", "log", "process"))
	defer audit.Close()
	m.RequireAudit = cfg.Production
	m.Audit = func(action, name, result string) error {
		versions := map[string]string{}
		for _, s := range m.Status() {
			if name == "" || s.Name == name {
				versions[fmt.Sprintf("%s/%d", s.Name, s.PID)] = s.BuildID
			}
		}
		now := time.Now().UTC()
		record, err := json.Marshal(map[string]any{"at": now.UnixMilli(), "action": action, "target": name, "result": result, "versions": versions})
		if err != nil {
			return err
		}
		return audit.WriteEntry(&log.LogEntry{Time: now, Level: "info", Message: string(record)})
	}
	return true, m.Run(ctx)
}

type ProcessControl struct {
	console.Command
	Action string
}

func (c *ProcessControl) Configure() {
	c.Signature = "process:" + c.Action
	c.Description = map[string]string{
		"start":    "启动项目后台进程或恢复指定实例",
		"status":   "查询本机进程状态",
		"stop":     "停止指定实例或整组服务",
		"restart":  "重启指定实例",
		"logs":     "读取指定实例最近的输出",
		"reload":   "重新读取进程配置并应用差异",
		"upgrade":  "升级可交接的后台进程，生产环境使用签名制品",
		"rollback": "切换到部署方提供并验签的上一版本",
		"drain":    "停止接收新工作，等待在途工作完成后退出",
	}[c.Action]
	if c.Action != "reload" && c.Action != "upgrade" && c.Action != "rollback" {
		c.AddArgument("name", "进程实例名称", c.Action == "logs" || c.Action == "restart" || c.Action == "drain")
	}
	c.AddBoolOption("json", "", "以 JSON 输出")
}
func (c *ProcessControl) Execute(input *console.Input, out *console.Output) error {
	name := input.GetArgument(0)
	if c.Action == "start" && name == "" {
		_, err := supervise(input.Context(), c.App.GetRootPath(), nil, out, process.Probe{})
		return err
	}
	reply, err := process.ControlContext(input.Context(), c.App.GetRootPath(), c.Action, name)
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
	case "status", "upgrade", "rollback":
		out.Writeln("名称\tPID\t版本\t状态\t就绪\t在途\t完成\t失败\t超时\t重启次数\t最近退出")
		for _, s := range reply.Processes {
			out.Writeln(fmt.Sprintf("%s\t%d\t%s\t%s\t%t\t%d\t%d\t%d\t%d\t%d\t%q", s.Name, s.PID, s.BuildID, s.State, s.Ready, s.Active, s.Succeeded, s.Failed, s.TimedOut, s.Restarts, s.LastExit))
			if (c.Action == "upgrade" || c.Action == "rollback") && !s.Handoff {
				out.Warning(s.Name + " 已保留原版，HTTP 请由网关切流，其他进程需单独安排重启")
			}
		}
	default:
		out.Success("管理指令已接收")
	}
	return out.Err()
}
