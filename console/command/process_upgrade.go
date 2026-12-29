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
	catalogTimeout        = 30 * time.Second              // 读取候选宿主清单的最长时间。
)

type workerEntry struct {
	Name     string
	Revision string
	Disabled bool
	Handoff  bool
}

// WriteWorkerCatalog 不输出外部进程的命令、环境变量或工作目录。
func WriteWorkerCatalog(root string, commands []console.ICommand, out io.Writer) error {
	cfg, err := processConfiguration(root)
	if err != nil {
		return err
	}
	entries := []workerEntry{}
	for _, cmd := range commands {
		w, ok := cmd.(*worker.Command)
		if !ok {
			continue
		}
		spec, err := w.Process(cfg, "")
		if err != nil {
			return err
		}
		entry := workerEntry{Name: spec.Name, Disabled: spec.Disabled}
		if spec.Handoff && spec.Managed && len(spec.Command) == 2 && spec.Command[1] == spec.Name && spec.Command[0] == "" {
			entry.Handoff, entry.Revision = true, spec.Revision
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

func (b workerBuild) catalog(ctx context.Context, root string) ([]process.Spec, error) {
	ctx, cancel := context.WithTimeout(ctx, catalogTimeout)
	defer cancel()
	// 仅运行当前管理器在独立目录中编译的宿主，参数由框架固定。
	cmd := exec.CommandContext(ctx, b.path, WorkerCatalogArgument)
	cmd.Dir = root
	if b.signed {
		if digest, e := release.Digest(b.path); e != nil || digest != b.id {
			return nil, errors.New("已验签程序发生变化")
		}
		cmd.Env = (process.Spec{RestrictEnv: true}).Environment()
	}
	data, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("读取新版进程清单失败: %w", err)
	}
	var entries []workerEntry
	if err = json.Unmarshal(data, &entries); err != nil || entries == nil {
		return nil, errors.New("新版进程清单无效，保持原版")
	}
	specs := make([]process.Spec, 0, len(entries))
	for _, e := range entries {
		if e.Name == process.HTTP {
			return nil, errors.New("http 是保留进程名称")
		}
		if !e.Handoff {
			specs = append(specs, process.Spec{Name: e.Name, Disabled: e.Disabled})
			continue
		}
		specs = append(specs, process.Spec{Name: e.Name, Revision: e.Revision, Disabled: e.Disabled, Managed: true, Handoff: true, BuildID: b.id, Command: []string{b.path, e.Name}})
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
			_ = os.RemoveAll(dir)
			specs, err := plan(current)
			return specs, nil, err
		}
		specs, err := plan(b)
		if err != nil {
			_ = os.RemoveAll(dir)
			return nil, nil, err
		}
		if len(specs) == 0 && len(m.Status()) == 0 {
			_ = os.RemoveAll(dir)
			return nil, nil, errors.New("未发现可升级的进程")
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
