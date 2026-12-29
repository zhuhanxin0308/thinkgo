package command

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/console"
)

func TestMakeBackground(t *testing.T) {
	base := prepareStaticProjectCommands(t)
	app := &framework.App{BasePath: base, ApplicationPath: filepath.Join(base, "app")}
	for _, tc := range []struct{ kind, layer, adapter string }{
		{"schedule", "schedule", "worker.Schedules("}, {"worker", "queue", "worker.Consumers("}, {"process", "process", "worker.External("},
	} {
		c := &MakeBackground{Kind: tc.kind}
		c.Configure()
		c.SetApp(app)
		in := console.NewInput("Refresh", "--app", "admin")
		if err := in.Parse(c.GetArgumentDefinitions(), c.GetOptionDefinitions()); err != nil {
			t.Fatal(err)
		}
		if err := c.Execute(in, generatorTestOutput()); err != nil {
			t.Fatal(tc.kind, err)
		}
		data, err := os.ReadFile(filepath.Join(base, "app", "admin", tc.layer, "refresh.go"))
		if err != nil || !strings.Contains(string(data), "type Refresh struct") {
			t.Fatal(err, string(data))
		}
		if !strings.Contains(readGeneratedDiscoverySource(t, base, projectCommandDiscoveryPath), tc.adapter) {
			t.Fatal("生成后未刷新注册清单")
		}
		if err := c.Execute(in, generatorTestOutput()); err == nil {
			t.Fatal("不能覆盖已有组件")
		}
	}
	// 类型发现不检查函数体，额外编译生成的清单，避免模板中的容器调用只通过静态发现。
	build := exec.CommandContext(t.Context(), "go", "build", "-mod=mod", "./cmd/think/commandautoload")
	build.Dir = base
	build.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("生成组件不能编译 %v: %s", err, output)
	}
}
