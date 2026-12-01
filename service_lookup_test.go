package framework

import (
	"log"
	"testing"

	applicationlog "github.com/zhuhanxin0308/thinkgo/v3/testdata/application/log"
	projectlog "github.com/zhuhanxin0308/thinkgo/v3/testdata/project/log"
)

type lookupService[T any] struct{}

func (*lookupService[T]) Register() {}

// 两个清单中的同名服务和使用它们的泛型实例都应可独立寻址。
func TestGetServiceByImportPath(t *testing.T) {
	const module = "github.com/zhuhanxin0308/thinkgo/v3"
	const projectPackage = module + "/testdata/project/log"
	const applicationPackage = module + "/testdata/application/log"
	project, child := &projectlog.Logger{}, &applicationlog.Logger{}
	left, right := &lookupService[projectlog.Logger]{}, &lookupService[applicationlog.Logger]{}
	for _, order := range [][]any{{project, child}, {child, project}} {
		app := NewAppUninitialized(t.TempDir())
		t.Cleanup(func() { _ = app.Close() })
		if err := app.RegisterGlobalComponents(GlobalApplicationComponents{Services: []any{order[0], left}}); err != nil {
			t.Fatal(err)
		}
		if err := app.RegisterApplicationComponents(ApplicationComponents{Services: []any{order[1], right}}); err != nil {
			t.Fatal(err)
		}
		for name, expected := range map[string]any{
			"*log.Logger":                                                      order[0],
			"*" + projectPackage + ".Logger":                                   project,
			"*" + applicationPackage + ".Logger":                               child,
			"*" + module + ".lookupService[" + projectPackage + ".Logger]":     left,
			"*" + module + ".lookupService[" + applicationPackage + ".Logger]": right,
		} {
			if got := app.GetService(name); got != expected {
				t.Errorf("%s 应查到 %T，得到 %T", name, expected, got)
			}
		}
		if app.GetService(project) != project || app.GetService(child) != child {
			t.Fatal("按实例类型查找返回了另一个包的服务")
		}
	}
}

func TestGetServiceDistinguishesShortImportPathAndDisplayName(t *testing.T) {
	// 标准库提供真实单段导入路径；该边界只依赖已登记类型的反射身份。
	project, shortPath := &projectlog.Logger{}, &log.Logger{}
	app := &App{applicationServices: []*applicationServiceProvider{{service: project}, {service: shortPath}}}
	if app.GetService("*log.Logger") != project || app.GetService(`*"log".Logger`) != shortPath {
		t.Fatal("短显示名应保留首项，显式导入路径必须返回指定包的类型")
	}

	// 函数作用域允许在同一包内定义两个同名类型，其限定名称也可能相同。
	first := func() any {
		type Local struct{ projectlog.Logger }
		return &Local{}
	}()
	second := func() any {
		type Local struct{ projectlog.Logger }
		return &Local{}
	}()
	app = &App{applicationServices: []*applicationServiceProvider{{service: first}, {service: second}}}
	if app.GetService(`*"github.com/zhuhanxin0308/thinkgo/v3".Local`) != nil || app.GetService(second) != second {
		t.Fatal("不能将有歧义的限定名解析为另一类型；按实例类型仍应精确命中")
	}
}
