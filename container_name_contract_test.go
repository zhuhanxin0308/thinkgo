package framework

import (
	"errors"
	"reflect"
	"strconv"
	"testing"
)

// 应用字符串入口和应用容器直接写入须遵守同一名称合同，拒绝时不创建绑定或推进代际。
func TestApplicationContainerRejectsUnreadableServiceNames(t *testing.T) {
	app := NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })
	root := app.Container()
	state := root.sharedState()
	initialSequence := state.sequence
	for _, method := range []func(string, interface{}) error{
		app.Bind, app.BindFactory, app.BindScoped, app.Instance,
		root.TryBind, root.TryBindFactory, root.TryBindScoped, root.TryInstance,
	} {
		for _, name := range []string{"", " ", " cache.v2", "service\u3000"} {
			if err := method(name, "value"); !errors.Is(err, ErrInvalidServiceName) {
				t.Errorf("拒绝非法名称 %q 时返回 %v", name, err)
			}
			if state.sequence != initialSequence || app.Has(name) {
				t.Fatalf("拒绝 %q 后仍有绑定或代际变化", name)
			}
			if _, err := app.MakeContext(t.Context(), name); !errors.Is(err, ErrInvalidServiceName) {
				t.Fatalf("应用读写入口名称合同不一致: %v", err)
			}
		}
	}
	const valid = "reports summary.v2"
	if err := root.TryInstance(valid, "first"); err != nil {
		t.Fatal(err)
	}
	if err := app.Instance(valid, "second"); err != nil {
		t.Fatal(err)
	}
	got, err := app.Make(valid)
	if err != nil || got != "second" {
		t.Fatalf("合法名称和覆盖未保留: %v, %v", got, err)
	}
}

// 裸容器的字面键仍可使用，接入应用前的旧绑定仍允许显式删除。
func TestStandaloneContainerCanCleanUpLegacyServiceNames(t *testing.T) {
	bare := NewContainer()
	const name = " legacy "
	if err := bare.TryInstance(name, "existing"); err != nil {
		t.Fatal(err)
	}
	if got, err := bare.Make(name); got != "existing" || err != nil {
		t.Fatalf("裸容器字面键读取错误: %v, %v", got, err)
	}
	app := &App{container: bare}
	if err := app.Delete(name); err != nil || bare.Has(name) {
		t.Fatalf("历史字面键清理失败: %v", err)
	}
}

func TestContainerDeleteReleasesHistoricalNames(t *testing.T) {
	for _, register := range []bool{false, true} {
		name := "删除缺失服务"
		if register {
			name = "注册后删除"
		}
		t.Run(name, func(t *testing.T) {
			container := NewContainer()
			const distinctNames = 1024
			for index := range distinctNames {
				key := "temporary." + strconv.Itoa(index)
				if register {
					container.Instance(key, index)
				}
				container.Delete(key)
			}
			// 没有活跃服务或在途构建时，各名称索引都应为空；桶容量不影响此断言。
			state := reflect.ValueOf(container.sharedState()).Elem()
			for index := range state.NumField() {
				field := state.Field(index)
				if field.Kind() == reflect.Map && field.Type().Key().Kind() == reflect.String && field.Len() != 0 {
					t.Errorf("索引 %s 仍保留 %d 个名称", state.Type().Field(index).Name, field.Len())
				}
			}
		})
	}
}
