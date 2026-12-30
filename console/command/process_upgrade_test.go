package command

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/console"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/release"
	"github.com/zhuhanxin0308/thinkgo/v3/process"
	"github.com/zhuhanxin0308/thinkgo/v3/worker"
)

type retainedService struct{ process.External }

func (s *retainedService) Configure() {
	s.Name = "sidecar"
	s.Command = []string{"tool", "private-command"}
	s.Env = map[string]string{"TOKEN": "private-token"}
}

func TestCatalogReportsUnsupportedWithoutSecrets(t *testing.T) {
	var out bytes.Buffer
	root := t.TempDir()
	cmds := []console.ICommand{worker.External(&retainedService{}), worker.Consumers(), worker.Schedules(), &Version{}}
	if err := WriteWorkerCatalog(root, cmds, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "private-") || !strings.Contains(out.String(), "sidecar") {
		t.Fatal("缺少保留进程标识，或清单包含敏感参数")
	}
	var data []workerEntry
	if err := json.Unmarshal(out.Bytes(), &data); err != nil || len(data) != 3 {
		t.Fatal(err, data)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	build, err := identifyBuild(exe)
	if err != nil || build.id == "" {
		t.Fatal(err)
	}
	ctx := WithProcesses(t.Context(), cmds)
	specs, err := processPlan(ctx, root, build, build, []string{"--no-reload"}, process.Probe{})
	if err != nil || len(specs) != 2 || !specs[0].Drain || specs[1].Handoff {
		t.Fatal(err, specs)
	}
}

func TestCatalogResolvesOnlySelectedWorker(t *testing.T) {
	root := t.TempDir()
	writeDiscoveryFixture(t, root, "config/process.json", `{"production":true,"processes":{"schedule:work":{"inherit_env":["SCHEDULE_SWITCH"]}}}`)
	commands := []console.ICommand{&Version{}, worker.Schedules(), worker.Consumers()}
	var out bytes.Buffer
	if err := WriteWorkerCatalog(root, commands, &out, catalogDiscovery); err != nil {
		t.Fatal(err)
	}
	var entries []workerEntry
	if err := json.Unmarshal(out.Bytes(), &entries); err != nil || len(entries) != 2 {
		t.Fatal(err, entries)
	}
	if entries[0].Name != process.Schedule || entries[0].Index == nil || *entries[0].Index != 0 || commands[1].GetDescription() != "" {
		t.Fatal("需要独立环境的调度命令已在发现阶段提前初始化", entries)
	}
	if entries[1].Name != process.Queue || entries[1].Index != nil || !entries[1].Disabled {
		t.Fatal("无额外白名单的队列应直接解析", entries)
	}
	out.Reset()
	if err := WriteWorkerCatalog(root, commands, &out, "0"); err != nil {
		t.Fatal(err)
	}
	entries = nil
	if err := json.Unmarshal(out.Bytes(), &entries); err != nil || len(entries) != 1 || entries[0].Name != process.Schedule || entries[0].Index != nil || !entries[0].Disabled || !entries[0].Handoff {
		t.Fatal("独立解析包含其他命令或丢失调度状态", entries, err)
	}
	for _, args := range [][]string{{"-1"}, {"2"}, {"bad"}, {"1", "2"}} {
		out.Reset()
		if err := WriteWorkerCatalog(root, commands, &out, args...); err == nil || out.Len() != 0 {
			t.Fatal("非法清单下标不应返回内容", args)
		}
	}
}

func TestUpgradeUsesIsolatedCatalog(t *testing.T) {
	if testing.Short() {
		t.Skip("测试需要编译应用宿主")
	}
	const module = "example.com/testupgrade" // 独立测试应用的模块路径。
	root := t.TempDir()
	sources, err := projectSources(module)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range sources {
		writeDiscoveryFixture(t, root, name, string(data))
	}
	writeDiscoveryModuleFixture(t, root, module)
	// 首次安装依赖只作用于临时测试项目，升级必须使用只读模块文件。
	bootstrap := exec.CommandContext(t.Context(), "go", "build", "-mod=mod", "-o", filepath.Join(t.TempDir(), "bootstrap"), "./cmd/think")
	bootstrap.Dir = root
	bootstrap.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
	if out, err := bootstrap.CombinedOutput(); err != nil {
		t.Fatalf("准备测试项目失败 %v %s", err, out)
	}
	writeDiscoveryFixture(t, root, "app/index/schedule/added.go", `package schedule
import("context";"github.com/zhuhanxin0308/thinkgo/v3/schedule")
type Added struct{schedule.Task}
func(j *Added)Configure(){j.Name="added";j.EverySeconds(1)}
func(j *Added)Execute(ctx context.Context)error{return ctx.Err()}
`)
	path := filepath.Join(root, projectCommandDiscoveryPath)
	before, _ := os.ReadFile(path)
	original, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	m, err := process.NewManager(root, []process.Spec{{Name: "plain", Command: []string{original}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// 同一项目可以从目录别名进入。Go 按工作目录加载包，父进程的 PWD 可能仍是原路径。
	buildRoot := root
	alias := filepath.Join(t.TempDir(), "project-alias")
	if err := os.Symlink(root, alias); err == nil {
		t.Setenv("PWD", root)
		buildRoot = alias
	}
	cleanup := installUpgrades(m, t.Context(), buildRoot, workerBuild{path: original}, nil, process.Probe{})
	defer cleanup()
	specs, finish, err := m.Upgrade(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(specs) != 1 || !specs[0].Handoff || specs[0].Name != process.Schedule {
		t.Fatal(specs)
	}
	finish(true)
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatal("编译候选版本不应改写原清单")
	}
	same, err := m.Reload()
	if err != nil || len(same) != 1 || same[0].BuildID != specs[0].BuildID {
		t.Fatal(same, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := (workerBuild{path: original}).catalog(ctx, root, process.Config{}); err == nil {
		t.Fatal("未响应取消请求")
	}
	// 编译失败不得覆盖已经通过交接的程序。即使工作区此时不能编译，仍应能读回旧清单。
	writeDiscoveryFixture(t, root, "app/index/schedule/added.go", "package schedule\nfunc incomplete(")
	if _, _, err := m.Upgrade(t.Context()); err == nil {
		t.Fatal("发现阶段未拒绝错误语法")
	}
	if current, err := m.Reload(); err != nil || len(current) != 1 || current[0].BuildID != specs[0].BuildID {
		t.Fatal("失败的构建影响了现有程序", current, err)
	}
}

func TestRejectInvalidWorkerBuild(t *testing.T) {
	root := t.TempDir()
	if _, err := identifyBuild(filepath.Join(root, "missing")); err == nil {
		t.Fatal("不存在的可执行文件获得了构建标识")
	}
	writeDiscoveryFixture(t, root, "config/process.json", `{"schedule":{"mode":"cluster"}}`)
	var out bytes.Buffer
	if err := WriteWorkerCatalog(root, nil, &out); err == nil || out.Len() != 0 {
		t.Fatal("无效配置生成了可交接清单")
	}
	if _, err := processPlan(t.Context(), root, workerBuild{}, workerBuild{}, nil, process.Probe{}); err == nil {
		t.Fatal("无效配置产生了启动计划")
	}
	if _, err := supervise(t.Context(), root, nil, nil, process.Probe{}); err == nil {
		t.Fatal("无效配置意外启动管理器")
	}
	if _, err := supervise(t.Context(), t.TempDir(), nil, nil, process.Probe{}); err == nil {
		t.Fatal("空组件集合不应启动独立后台管理器")
	}
}

func TestSignedOnlyRuntime(t *testing.T) {
	root := t.TempDir()
	writeDiscoveryFixture(t, root, "config/process.json", `{"production":true}`)
	t.Setenv(release.KeyEnv, "")
	if _, err := StageProduction(root, t.TempDir(), release.Current); err == nil {
		t.Fatal("缺少签名不应编译本地源码")
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(release.KeyEnv, base64.StdEncoding.EncodeToString(pub))
	for _, slot := range []string{release.Current, release.Previous} {
		file := filepath.Join("runtime", "thinkgo", slot, release.Filename())
		writeDiscoveryFixture(t, root, file, slot)
		digest := sha256.Sum256([]byte(slot))
		writeDiscoveryFixture(t, root, file+".sig", string(ed25519.Sign(key, digest[:])))
		path, err := StageProduction(root, t.TempDir(), slot)
		if err != nil || path == "" {
			t.Fatal(path, err)
		}
		if data, e := os.ReadFile(path); e != nil || string(data) != slot {
			t.Fatal(e)
		}
	}
}
