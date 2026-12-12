package command

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/console"
)

// TestNestedGeneratorsProduceUsableApplication 验证分层控制器、模型和验证器会进入真实编译注册清单。
func TestNestedGeneratorsProduceUsableApplication(t *testing.T) {
	base := t.TempDir()
	writeGeneratorTestModule(t, base)
	app := framework.NewAppUninitialized(base)
	t.Cleanup(func() { _ = app.Close() })
	cli := console.NewConsole(app)
	for _, command := range []console.ICommand{&MakeController{}, &MakeModel{}, &MakeValidate{}} {
		if err := cli.Register(command); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"make:controller", "admin@account/User"}, {"make:model", "admin@account/User"}, {"make:validate", "admin@account/User"}} {
		if err := cli.Run(args...); err != nil {
			t.Fatalf("生成分层组件失败: %v", err)
		}
	}
	// 在生成的宿主里按真实类型检查注册结果，避免把动作清单中的同名键误算成组件。
	writeDiscoveryFixture(t, base, "nested_components_test.go", `package main

import (
	"reflect"
	"slices"
	"testing"

	"example.com/project/app/admin"
	controller "example.com/project/app/admin/controller/account"
	model "example.com/project/app/admin/model/account"
	validate "example.com/project/app/admin/validate/account"
	"github.com/zhuhanxin0308/thinkgo/v3/testkit"
)

func TestNestedComponents(t *testing.T) {
	app := testkit.New(t, testkit.Options{Register: admin.Definition().Register}).App()
	const name = "account.User"
	instance, err := app.Make(name)
	if err != nil { t.Fatal(err) }
	if _, ok := instance.(*controller.User); !ok { t.Fatalf("控制器类型错误: %T", instance) }
	action, ok := app.ControllerAction(reflect.TypeOf(instance), "Read")
	if !ok || action.Invoke == nil || !slices.Equal(action.ParameterNames, []string{"id"}) {
		t.Fatalf("缺少 Read(id) 动作: %v", action.ParameterNames)
	}
	if !slices.Contains(app.RegisteredModelTypes(), reflect.TypeFor[model.User]()) {
		t.Fatal("未注册分层模型")
	}
	validator, err := app.Make(app.ParseClass("validate", name))
	if err != nil { t.Fatal(err) }
	if _, ok := validator.(*validate.User); !ok { t.Fatalf("验证器类型错误: %T", validator) }
}
`)
	for _, layer := range []string{"controller", "model", "validate"} {
		content := readGeneratedFile(t, base, "app", "admin", layer, "account", "user.go")
		if !strings.Contains(content, "package account") {
			t.Fatalf("生成包名不匹配目标目录: %s", content)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, "go", "test", "-mod=mod", "./...")
	command.Dir = base
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("生成项目无法编译: %v\n%s", err, output)
	}
}

// TestNestedGeneratorRejectsTraversalBeforeWriting 验证子包支持不会放宽路径穿越保护。
func TestNestedGeneratorRejectsTraversalBeforeWriting(t *testing.T) {
	for _, name := range []string{"admin@../User", "admin@account/../User", "admin@account//User", "admin@/User", `admin@C:\User`, "admin@account/./User"} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			app := framework.NewAppUninitialized(base)
			t.Cleanup(func() { _ = app.Close() })
			command := &MakeController{Command: console.Command{App: app}}
			if err := command.Execute(console.NewInput(name), generatorTestOutput()); err == nil {
				t.Fatalf("危险名称未被拒绝: %s", name)
			}
			if matches, err := filepath.Glob(filepath.Join(base, "app", "*")); err != nil || len(matches) != 0 {
				t.Fatalf("拒绝前产生了应用文件: %v %v", matches, err)
			}
		})
	}
}
