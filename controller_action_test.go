package framework

import (
	"errors"
	"reflect"
	"slices"
	"testing"
)

type actionTestController struct{}

func (*actionTestController) Show(id int) int { return id }
func (*actionTestController) Empty()          {}

func TestControllerActionRegistry(t *testing.T) {
	app := NewConsoleAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })
	controller := &actionTestController{}
	names := []string{"id"}
	actions := map[string]ControllerAction{
		"Show": {ParameterNames: names, Invoke: func(receiver any, arguments []reflect.Value) (any, error) {
			return receiver.(*actionTestController).Show(arguments[0].Interface().(int)), nil
		}},
		"Empty": {},
	}
	if err := app.RegisterApplicationComponents(ApplicationComponents{
		Controllers:       map[string]any{"v1.User": controller},
		ControllerActions: map[string]map[string]ControllerAction{"v1.User": actions},
	}); err != nil {
		t.Fatal(err)
	}
	names[0] = "other"
	delete(actions, "Show")
	for _, typ := range []reflect.Type{reflect.TypeOf(controller), reflect.TypeOf(*controller)} {
		action, ok := app.ControllerAction(typ, "Show")
		if !ok || !slices.Equal(action.ParameterNames, []string{"id"}) || action.Invoke == nil {
			t.Fatalf("动作元数据与装配时不一致：%v", action.ParameterNames)
		}
		action.ParameterNames[0] = "changed"
		result, err := action.Invoke(controller, []reflect.Value{reflect.ValueOf(7)})
		if err != nil || result != 7 {
			t.Fatalf("调用结果错误：%v，%v", result, err)
		}
	}
	if action, ok := app.ControllerAction(reflect.TypeOf(controller), "Empty"); !ok || action.Invoke != nil {
		t.Fatal("未提供直接调用函数时仍需保留方法元数据")
	}
	for _, instance := range []*App{nil, {}, app} {
		for _, typ := range []reflect.Type{nil, reflect.TypeOf(1), reflect.TypeOf(&controller)} {
			if _, ok := instance.ControllerAction(typ, "Show"); ok {
				t.Fatal("未注册的控制器不得匹配动作")
			}
		}
	}
	if _, ok := app.ControllerAction(reflect.TypeOf(controller), "show"); ok {
		t.Fatal("不得猜测方法名大小写")
	}
}

func TestControllerActionRejectsStaleMetadata(t *testing.T) {
	for description, actions := range map[string]map[string]map[string]ControllerAction{
		"未注册的控制器": {"Missing": {"Empty": {}}},
		"方法不存在":   {"User": {"Old": {}}},
		"形参数量不匹配": {"User": {"Show": {}}},
	} {
		t.Run(description, func(t *testing.T) {
			app := NewConsoleAppUninitialized(t.TempDir())
			t.Cleanup(func() { _ = app.Close() })
			err := app.RegisterApplicationComponents(ApplicationComponents{
				Controllers:       map[string]any{"User": &actionTestController{}},
				ControllerActions: actions,
			})
			if !errors.Is(err, ErrInvalidRegistration) || len(app.snapshotControllerRegistry()) != 0 {
				t.Fatalf("过期清单不应写入注册表：%v", err)
			}
		})
	}
}

// TestControllerActionRegistrationWindow 保证手写注册和发现清单受同一个装配窗口约束。
func TestControllerActionRegistrationWindow(t *testing.T) {
	var app *App
	controller := &actionTestController{}
	if err := app.RegisterController("Empty", controller); !errors.Is(err, ErrNilApplication) {
		t.Fatalf("空应用错误不正确：%v", err)
	}
	app = NewConsoleAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })
	app.closeApplicationRegistration()
	if err := app.RegisterController("Manual", controller); !errors.Is(err, ErrApplicationRegistrationClosed) {
		t.Fatalf("装配关闭后应拒绝手写注册：%v", err)
	}
	err := app.RegisterApplicationComponents(ApplicationComponents{
		Controllers:       map[string]any{"User": controller},
		ControllerActions: map[string]map[string]ControllerAction{"User": {"Empty": {}}},
	})
	if !errors.Is(err, ErrApplicationRegistrationClosed) {
		t.Fatalf("装配关闭后应拒绝写入组件：%v", err)
	}
	if _, ok := app.ControllerAction(reflect.TypeOf(controller), "Empty"); ok {
		t.Fatal("已关闭的应用不能发布新动作")
	}
}
