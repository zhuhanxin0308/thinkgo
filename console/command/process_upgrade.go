package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/console"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/gotool"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/release"
	"github.com/zhuhanxin0308/thinkgo/v3/process"
	"github.com/zhuhanxin0308/thinkgo/v3/worker"
)

const (
	WorkerCatalogArgument = "--thinkgo-worker-catalog-v1" // 仅在运行时宿主内读取可交接的命令清单。
	catalogDiscovery      = "discover"                    // 先定位有独立白名单的命令，再分别解析。
	servicePrefix         = "worker:"                     // 自定义 Worker 的命令签名前缀。
	catalogTimeout        = 30 * time.Second              // 读取候选宿主清单的最长时间。
)

type workerEntry struct {
	Index    *int `json:",omitempty"` // 当前制品中 worker.Providers 返回的进程声明下标。
	Name     string
	Revision string
	Disabled bool
	Managed  bool
	Handoff  bool
}

// 内置命令已有签名，不提前初始化任务。自定义 Worker 只需命名，外部命令仍由原定义管理。
func workerRole(w *worker.Command) string {
	if w.GetSignature() == "" {
		w.Configure()
	}
	name := w.GetSignature()
	if name == process.Schedule || name == process.Queue || strings.HasPrefix(name, servicePrefix) {
		return name
	}
	return ""
}

// WriteWorkerCatalog 不输出外部进程的命令、环境变量或工作目录。
func WriteWorkerCatalog(root string, commands []console.ICommand, out io.Writer, selection ...string) error {
	cfg, err := processConfiguration(root)
	if err != nil {
		return err
	}
	providers := worker.Providers(commands)
	discover := len(selection) == 1 && selection[0] == catalogDiscovery
	if len(selection) > 0 && !discover {
		index, err := strconv.Atoi(selection[0])
		if len(selection) != 1 || err != nil || index < 0 || index >= len(providers) {
			return errors.New("进程清单下标无效")
		}
		providers = providers[index : index+1]
	}
	entries := []workerEntry{}
	for i, cmd := range providers {
		w, ok := cmd.(*worker.Command)
		if !ok {
			continue
		}
		if discover {
			if name := workerRole(w); name != "" && len(cfg.Processes[name].InheritEnv) > 0 {
				entries = append(entries, workerEntry{Name: name, Index: &i})
				continue
			}
		}
		spec, err := w.Process(cfg, "")
		if err != nil {
			return err
		}
		entry := workerEntry{Name: spec.Name, Disabled: spec.Disabled}
		if spec.Managed && len(spec.Command) == 2 && spec.Command[1] == spec.Name && spec.Command[0] == "" {
			entry.Managed, entry.Handoff, entry.Revision = true, spec.Handoff, spec.Revision
		}
		entries = append(entries, entry)
	}
	return json.NewEncoder(out).Encode(entries)
}

type workerBuild struct {
	path, id string
	signed   bool
}

func identifyBuild(path string) (workerBuild, error) {
	digest, err := release.Digest(path)
	return workerBuild{path: path, id: digest}, err
}

// ProductionMode 统一独立命令、运行宿主和进程管理器的部署模式判定。
func ProductionMode(root string) (bool, error) {
	cfg, err := processConfiguration(root)
	return cfg.Production, err
}

// StageProduction 在任何源码发现和编译之前判断部署模式。生产失败时禁止回退源码。
func StageProduction(root, dir, slot string) (string, error) {
	production, err := ProductionMode(root)
	if err != nil || !production {
		return "", err
	}
	return release.Stage(filepath.Join(root, "runtime", "thinkgo"), slot, dir)
}

// 发现结果只在本次编译的 Go overlay 中可见，失败时不改写项目清单或触发 HTTP 热重载。
func compileWorkers(ctx context.Context, root, dir string) (workerBuild, error) {
	app := &framework.App{BasePath: root, ApplicationPath: filepath.Join(root, "app")}
	sources, err := nativeApplicationDiscoverySources(app)
	if err != nil {
		return workerBuild{}, err
	}
	overlay := struct{ Replace map[string]string }{map[string]string{}}
	for i, src := range sources {
		path := filepath.Join(dir, fmt.Sprintf("source-%d.go", i))
		if err = os.WriteFile(path, src.source, 0600); err != nil {
			return workerBuild{}, err
		}
		overlay.Replace[filepath.Join(root, src.relativePath)] = path
	}
	data, err := json.Marshal(overlay)
	if err != nil {
		return workerBuild{}, err
	}
	index := filepath.Join(dir, "overlay.json")
	if err = os.WriteFile(index, data, 0600); err != nil {
		return workerBuild{}, err
	}
	path := filepath.Join(dir, "think-runtime")
	if runtime.GOOS == "windows" {
		path += ".exe"
	}
	build := gotool.CommandContext(ctx, "build", "-mod=readonly", "-tags=thinkgo_runtime", "-overlay="+index, "-o", path, "./cmd/think")
	build.Dir = root
	if output, err := build.CombinedOutput(); err != nil {
		return workerBuild{}, fmt.Errorf("候选程序编译失败: %w\n%s", err, output)
	}
	return identifyBuild(path)
}

func (b workerBuild) readCatalog(ctx context.Context, root string, inherit []string, selection ...string) ([]workerEntry, error) {
	if b.signed {
		if digest, e := release.Digest(b.path); e != nil || digest != b.id {
			return nil, errors.New("已验签程序发生变化")
		}
	}
	// #nosec G204 G702 -- 只执行本次构建或验签的独立宿主，参数仅为清单标志、发现指令或静态命令下标。
	cmd := exec.CommandContext(ctx, b.path, append([]string{WorkerCatalogArgument}, selection...)...)
	cmd.Dir = root
	cmd.Env = (process.Spec{RestrictEnv: b.signed, InheritEnv: inherit}).Environment()
	data, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("读取新版进程清单失败: %w", err)
	}
	var entries []workerEntry
	if err = json.Unmarshal(data, &entries); err != nil || entries == nil {
		return nil, errors.New("新版进程清单无效，保持原版")
	}
	return entries, nil
}

func (b workerBuild) resolveWorker(ctx context.Context, root string, cfg process.Config, e workerEntry) (process.Spec, error) {
	if e.Name == process.HTTP {
		return process.Spec{}, errors.New("http 是保留进程名称")
	}
	if e.Index != nil {
		role, err := b.readCatalog(ctx, root, cfg.Processes[e.Name].InheritEnv, strconv.Itoa(*e.Index))
		if err != nil {
			return process.Spec{}, err
		}
		if len(role) != 1 || role[0].Name != e.Name || role[0].Index != nil {
			return process.Spec{}, errors.New("进程清单与独立解析的角色不一致")
		}
		e = role[0]
	}
	if !e.Managed {
		return process.Spec{Name: e.Name, Disabled: e.Disabled}, nil
	}
	return process.Spec{Name: e.Name, Revision: e.Revision, Disabled: e.Disabled, Managed: true, Handoff: e.Handoff, BuildID: b.id, Command: []string{b.path, e.Name}}, nil
}

func (b workerBuild) catalog(ctx context.Context, root string, cfg process.Config) ([]process.Spec, error) {
	var selection []string
	if b.signed {
		selection = []string{catalogDiscovery}
	}
	entries, err := b.readCatalog(ctx, root, nil, selection...)
	if err != nil {
		return nil, err
	}
	specs := make([]process.Spec, 0, len(entries))
	for _, e := range entries {
		spec, err := b.resolveWorker(ctx, root, cfg, e)
		if err != nil {
			return nil, err
		}
		specs = append(specs, spec)
	}
	return specs, nil
}

// 候选二进制只在整组切换成功后成为后续配置重载和异常重启的来源。
func installUpgrades(m *process.Manager, ctx context.Context, root string, original workerBuild, args []string, probe process.Probe) func() {
	current := original
	dirs := map[string]string{}
	plan := func(b workerBuild) ([]process.Spec, error) { return processPlan(ctx, root, original, b, args, probe) }
	m.Reload = func() ([]process.Spec, error) { return plan(current) }
	prepare := func(run context.Context, slot string) ([]process.Spec, func(bool), error) {
		dir, err := os.MkdirTemp("", "thinkgo-upgrade-*")
		if err != nil {
			return nil, nil, err
		}
		var b workerBuild
		if original.signed {
			var path string
			path, err = release.Stage(filepath.Join(root, "runtime", "thinkgo"), slot, dir)
			if err == nil {
				b, err = identifyBuild(path)
				b.signed = true
			}
		} else {
			b, err = compileWorkers(run, root, dir)
		}
		if err != nil {
			_ = os.RemoveAll(dir)
			return nil, nil, err
		}
		if b.id == current.id {
			b = current
		}
		specs, err := plan(b)
		if err != nil || b == current {
			_ = os.RemoveAll(dir)
			return specs, nil, err
		}
		dirs[dir] = b.id
		finish := func(success bool) {
			if success {
				current = b
			}
			used := map[string]bool{current.id: true}
			for _, s := range m.Status() {
				used[s.BuildID] = true
			}
			for path, id := range dirs {
				if !used[id] && os.RemoveAll(path) == nil {
					delete(dirs, path)
				}
			}
		}
		return specs, finish, nil
	}
	m.Upgrade = func(run context.Context) ([]process.Spec, func(bool), error) { return prepare(run, release.Current) }
	if original.signed {
		m.Rollback = func(run context.Context) ([]process.Spec, func(bool), error) { return prepare(run, release.Previous) }
	}
	return func() {
		for dir := range dirs {
			_ = os.RemoveAll(dir)
		}
	}
}
