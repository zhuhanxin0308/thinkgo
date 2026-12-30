package framework

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/cache"
	cacheDriver "github.com/zhuhanxin0308/thinkgo/v3/cache/driver"
	frameworkContext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/debug"
	"github.com/zhuhanxin0308/thinkgo/v3/exception"
	"github.com/zhuhanxin0308/thinkgo/v3/validate"
	"github.com/zhuhanxin0308/thinkgo/v3/view"
	viewDriver "github.com/zhuhanxin0308/thinkgo/v3/view/driver"
)

// TestBaseControllerThinkPHPBusinessAPI 验证控制器中间件、视图赋值、标准
// Result/Success/Error、Redirect、请求缓存和请求语言等业务入口。
func TestBaseControllerThinkPHPBusinessAPI(t *testing.T) {
	basePath := t.TempDir()
	app := NewAppUninitialized(basePath)
	t.Cleanup(func() { _ = app.Close() })
	app.cache = cache.NewCache(nil, cacheDriver.NewMemory())
	translationFile := filepath.Join(basePath, "zh-cn.json")
	if err := os.WriteFile(translationFile, []byte(`{"welcome":"你好，{:name}"}`), 0o600); err != nil {
		t.Fatalf("写入控制器语言包失败: %v", err)
	}
	if err := app.lang.Load(translationFile, "zh-cn"); err != nil {
		t.Fatalf("加载控制器语言包失败: %v", err)
	}
	request := frameworkContext.MustNewRequest(httptest.NewRequest(http.MethodGet, "http://example.com/", nil))
	request.Set(LangRequestKey, "zh-cn")
	controller := &Controller{App: app, Request: request}

	controller.Initialize()
	middlewares := []ControllerMiddleware{
		{Name: "auth", Only: []string{"index"}},
		{Name: "trace", Except: []string{"health"}},
	}
	controller.SetMiddleware(middlewares...)
	if !reflect.DeepEqual(controller.GetMiddleware(), middlewares) {
		t.Fatalf("控制器中间件声明错误: %#v", controller.GetMiddleware())
	}
	if controller.SetBatchValidate() != controller || !controller.batchValidate {
		t.Fatal("SetBatchValidate() 应开启批量验证并支持链式调用")
	}
	if controller.SetBatchValidate(false) != controller || controller.batchValidate {
		t.Fatal("SetBatchValidate(false) 应关闭批量验证")
	}
	controller.Assign("title", "ThinkPHP")
	controller.Assign("count", 2)
	if !reflect.DeepEqual(controller.viewData, map[string]interface{}{"title": "ThinkPHP", "count": 2}) {
		t.Fatalf("Assign 视图变量错误: %#v", controller.viewData)
	}

	assertControllerJSON := func(response *Response, expectedCode int, expectedMessage string, expectedData interface{}) {
		t.Helper()
		var payload map[string]interface{}
		if err := json.Unmarshal(response.GetBody(), &payload); err != nil {
			t.Fatalf("解析控制器 JSON 响应失败: %v", err)
		}
		if int(payload["code"].(float64)) != expectedCode || payload["msg"] != expectedMessage || !reflect.DeepEqual(payload["data"], expectedData) {
			t.Fatalf("控制器 JSON 响应错误: %#v", payload)
		}
	}
	assertControllerJSON(controller.Success(map[string]interface{}{"id": float64(7)}), 0, "success", map[string]interface{}{"id": float64(7)})
	assertControllerJSON(controller.Success("created", "保存成功"), 0, "保存成功", "created")
	assertControllerJSON(controller.Error("保存失败"), 1, "保存失败", nil)
	assertControllerJSON(controller.Error("权限不足", 40301), 40301, "权限不足", nil)
	assertControllerJSON(controller.Result(true, 12, "custom"), 12, "custom", true)

	redirect := controller.Redirect("/login")
	if redirect.GetStatus() != http.StatusFound || redirect.GetHeader("Location") != "/login" {
		t.Fatalf("控制器默认重定向错误: status=%d location=%q", redirect.GetStatus(), redirect.GetHeader("Location"))
	}
	redirect = controller.Redirect("/moved", http.StatusMovedPermanently)
	if redirect.GetStatus() != http.StatusMovedPermanently {
		t.Fatalf("控制器显式重定向状态错误: %d", redirect.GetStatus())
	}

	requestCache := controller.RequestCache()
	if requestCache == nil {
		t.Fatal("RequestCache 不应要求业务代码自行绑定调试 collector")
	}
	if err := requestCache.Set("controller", "cache", time.Minute); err != nil {
		t.Fatalf("控制器请求缓存写入失败: %v", err)
	}
	if value, found, err := app.cache.Get("controller"); err != nil || !found || value != "cache" {
		t.Fatalf("请求缓存没有共享应用 store: value=%#v found=%t err=%v", value, found, err)
	}
	if translated := controller.Lang("welcome", map[string]interface{}{"name": "ThinkGo"}); translated != "你好，ThinkGo" {
		t.Fatalf("控制器 Lang 翻译错误: %q", translated)
	}
	if controller.GetLang() != "zh-cn" {
		t.Fatalf("控制器请求语言错误: %q", controller.GetLang())
	}

	if (*Controller)(nil).SetBatchValidate() != nil || (*Controller)(nil).RequestCache() != nil {
		t.Fatal("nil Controller 链式配置与请求缓存必须安全返回 nil")
	}
	if (&Controller{}).RequestCache() != nil || (&Controller{App: &App{}}).RequestCache() != nil {
		t.Fatal("缺少 App 或 Cache 时 RequestCache 必须返回 nil")
	}
	if (&Controller{}).GetLang() != "" {
		t.Fatal("缺少 Request 时 GetLang 必须返回空语言")
	}
}

// TestBaseControllerNamedValidatorAPI 验证业务可直接使用 Validator.scene 名称，
// 容器解析、场景选择、自定义消息和异常生命周期无需接触底层验证器装配。
func TestBaseControllerNamedValidatorAPI(t *testing.T) {
	app := NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })
	validator := validate.NewValidator().
		SetRules(map[string]string{"email": "required|email", "name": "required|min:2"}).
		SetScenes(map[string][]string{"create": {"email", "name"}, "email": {"email"}})
	serviceName := app.ParseClass("validate", "User")
	if err := app.Instance(serviceName, validator); err != nil {
		t.Fatalf("注册命名验证器失败: %v", err)
	}
	controller := &Controller{App: app}
	if !controller.Validate(map[string]interface{}{"email": "user@example.com", "name": "ThinkGo"}, "User.create") {
		t.Fatal("命名场景验证有效数据应返回 true")
	}

	recovered := captureControllerValidationPanic(func() {
		controller.Validate(
			map[string]interface{}{"email": "invalid"},
			"User.email",
			map[string]string{"email.email": "邮箱格式错误"},
		)
	})
	validation, ok := recovered.(*exception.ValidateException)
	if !ok || validation.GetKey() != "email" || validation.GetError() != "邮箱格式错误" {
		t.Fatalf("命名验证器异常错误: %#v", recovered)
	}

	invalidCalls := []func(){
		func() { controller.Validate(nil, 7) },
		func() { controller.Validate(nil, map[string]string{}, "message") },
		func() { controller.Validate(nil, map[string]string{}, nil, "batch") },
		func() { controller.Validate(nil, map[string]string{}, nil, false, "extra") },
		func() { (&Controller{}).Validate(nil, "User") },
		func() { controller.Validate(nil, "") },
		func() {
			_ = app.Instance(app.ParseClass("validate", "Wrong"), "not-validator")
			controller.Validate(nil, "Wrong")
		},
		func() { controller.Validate(nil, validationContractStub{}, map[string]string{"field": "message"}) },
	}
	for index, call := range invalidCalls {
		if recovered = captureControllerValidationPanic(call); recovered == nil {
			t.Errorf("第 %d 个非法 Validate 调用必须触发 panic", index+1)
		}
	}

	result, err := controller.ValidateResult(map[string]interface{}{"date": "2026-08-26"}, map[string]string{"date": "date"})
	if err != nil || !result.Valid() {
		t.Fatalf("带 App 时 ValidateResult 应使用应用时区: result=%#v err=%v", result, err)
	}
}

type validationContractStub struct{}

func (validationContractStub) Validate(map[string]interface{}, ...validate.Option) (validate.Result, error) {
	return validate.Result{}, nil
}

func captureControllerValidationPanic(call func()) (recovered interface{}) {
	defer func() { recovered = recover() }()
	call()
	return nil
}

// TestNewResponseTopLevelFacade 验证业务控制器无需导入 context 子包即可创建响应。
func TestNewResponseTopLevelFacade(t *testing.T) {
	response := NewResponse().Content("ThinkPHP")
	if response.GetStatus() != http.StatusOK || response.GetContent() != "ThinkPHP" || response.Error() != nil {
		t.Fatalf("顶层 NewResponse 错误: status=%d body=%q err=%v", response.GetStatus(), response.GetContent(), response.Error())
	}
	if !errors.Is(NewResponse().Redirect("", http.StatusFound).Error(), frameworkContext.ErrInvalidRedirect) {
		t.Fatal("顶层 Response 必须保留 context 响应错误类型")
	}
}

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

// TestControllerStrictValidationPreservesThinkPHPArguments 验证严格开关不改变四参数签名和默认行为。
func TestControllerStrictValidationPreservesThinkPHPArguments(t *testing.T) {
	app := NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })
	rules := map[string]string{"name|姓名": "required", "role": "in:member,admin"}
	validator := validate.NewValidator().SetRules(rules).SetScenes(map[string][]string{
		"create": {"name", "role"}, "update": {"name"},
	})
	if err := app.Instance(app.ParseClass("validate", "Accounts"), validator); err != nil {
		t.Fatal(err)
	}
	controller := &Controller{App: app}
	data := map[string]interface{}{"name": "运营", "extra": true}
	if !controller.Validate(data, rules) {
		t.Fatal("默认模式应保持兼容")
	}
	if controller.SetStrictValidate() != controller {
		t.Fatal("严格开关必须支持链式调用")
	}
	for _, definition := range []interface{}{rules, validator, "Accounts", "Accounts.update"} {
		actual := captureControllerValidationPanic(func() {
			controller.Validate(data, definition, map[string]string{"extra.unknown_field": "不允许额外字段"}, true)
		})
		failure, ok := actual.(*exception.ValidateException)
		if !ok || !reflect.DeepEqual(failure.GetError(), map[string]string{"extra": "不允许额外字段"}) {
			t.Fatalf("严格校验未保留批量与自定义消息: definition=%T failure=%#v", definition, actual)
		}
	}
	if result, err := controller.ValidateResult(data, rules); err != nil || result.Valid() || result.Violations()[0].Field != "extra" {
		t.Fatalf("显式结果未启用严格校验: result=%v err=%v", result.Errors(), err)
	}
	if !reflect.DeepEqual(data, map[string]interface{}{"name": "运营", "extra": true}) {
		t.Fatal("严格校验不得过滤或修改输入")
	}
	sceneData := map[string]interface{}{"name": "运营", "role": "member"}
	if !controller.Validate(sceneData, "Accounts.create") {
		t.Fatal("创建场景声明的字段应通过")
	}
	if actual := captureControllerValidationPanic(func() { controller.Validate(sceneData, "Accounts.update") }); actual == nil {
		t.Fatal("更新场景不得借用创建场景的字段白名单")
	}
	controller.SetStrictValidate(false)
	if !controller.Validate(data, "Accounts.update") {
		t.Fatal("关闭严格校验后应恢复兼容行为")
	}
	var nilController *Controller
	if nilController.SetStrictValidate() != nil {
		t.Fatal("空控制器链式配置应保持为空")
	}
}

// TestControllerValidationUsesRequestLanguage 验证规则、实例、命名场景与显式结果入口的请求语言一致。
func TestControllerValidationUsesRequestLanguage(t *testing.T) {
	app := NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })
	for locale, content := range map[string]string{
		"zh-cn": `{"validate":{"default":{"required":"{:field}不能为空"}}}`,
		"en-us": `{"validate":{"default":{"required":"{:field} is required in English"}}}`,
	} {
		path := filepath.Join(t.TempDir(), locale+".json")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := app.lang.Load(path, locale); err != nil {
			t.Fatal(err)
		}
	}
	rules := map[string]string{"name|姓名": "required"}
	validator := validate.NewValidator().SetRules(rules).AddScene("create", []string{"name"})
	if err := app.Instance(app.ParseClass("validate", "Accounts"), validator); err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	const requests = 32
	for index := range requests {
		workers.Go(func() {
			locale, expected := "zh-cn", "姓名不能为空"
			if index%2 == 1 {
				locale, expected = "en-us", "姓名 is required in English"
			}
			request := frameworkContext.MustNewRequest(httptest.NewRequest(http.MethodGet, "/", nil))
			request.Set(LangRequestKey, locale)
			controller := &Controller{App: app, Request: request}
			controller.SetStrictValidate(index%2 == 0)
			for _, definition := range []interface{}{rules, validator, "Accounts", "Accounts.create"} {
				actual := captureControllerValidationPanic(func() { controller.Validate(nil, definition) })
				failure, ok := actual.(*exception.ValidateException)
				if !ok || failure.GetError() != expected {
					t.Errorf("控制器请求语言错误: locale=%s actual=%#v", locale, actual)
				}
			}
			result, err := controller.ValidateResult(nil, rules)
			if err != nil || result.FirstError() != expected {
				t.Errorf("显式结果语言错误: locale=%s result=%v err=%v", locale, result.Errors(), err)
			}
			actual := captureControllerValidationPanic(func() {
				controller.Validate(map[string]interface{}{"name": "运营", "extra": true}, "Accounts.create")
			})
			if (actual != nil) != (index%2 == 0) {
				t.Errorf("严格开关污染其他请求: strict=%v actual=%v", index%2 == 0, actual)
			}
		})
	}
	workers.Wait()
	if app.lang.GetLang() != "zh-cn" {
		t.Fatal("请求验证修改了共享语言服务")
	}
	if result, err := validator.Validate(nil); err != nil || result.FirstError() != "姓名 is required" {
		t.Fatalf("控制器污染了共享验证器默认语言: result=%v err=%v", result.Errors(), err)
	}
}

func TestControllerValidationMessagesAreRequestLocal(t *testing.T) {
	app := NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })
	const defaultMessage = "姓名是必填项"
	validator := validate.NewValidator().
		SetRules(map[string]string{"name|姓名": "required"}).
		SetMessages(map[string]string{"name.required": defaultMessage}).
		AddScene("create", []string{"name"})
	if err := app.Instance(app.ParseClass("validate", "Accounts"), validator); err != nil {
		t.Fatal(err)
	}
	check := func(definition interface{}, want string, arguments ...interface{}) {
		t.Helper()
		controller := &Controller{App: app}
		actual := captureControllerValidationPanic(func() { controller.Validate(nil, definition, arguments...) })
		failure, ok := actual.(*exception.ValidateException)
		if !ok || failure.GetError() != want {
			t.Errorf("验证消息跨请求污染: 期望 %q，实际 %#v", want, actual)
		}
	}
	definitions := []interface{}{validator, "Accounts.create"}
	for _, definition := range definitions {
		check(definition, "请求 A", map[string]string{"name.required": "请求 A"})
		check(definition, defaultMessage)
		check(definition, "请求 C", map[string]string{"name.required": "请求 C"})
		check(definition, defaultMessage)
	}
	var workers sync.WaitGroup
	for index := range 32 {
		workers.Go(func() {
			message := fmt.Sprintf("请求 %d", index)
			for _, definition := range definitions {
				check(definition, message, map[string]string{"name.required": message})
				check(definition, defaultMessage)
			}
		})
	}
	workers.Wait()
	if result, err := validator.Validate(nil); err != nil || result.FirstError() != defaultMessage {
		t.Fatalf("共享验证器默认消息已改变: %q, %v", result.FirstError(), err)
	}
}

// TestControllerViewUsesRequestLanguage 验证缓存模板在并发请求中使用各自语言且不会串请求。
func TestControllerViewUsesRequestLanguage(t *testing.T) {
	basePath := t.TempDir()
	viewPath := filepath.Join(basePath, "view")
	if err := os.MkdirAll(viewPath, 0o755); err != nil {
		t.Fatalf("创建视图目录失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(viewPath, "welcome.html"), []byte(`{{lang "welcome"}}`), 0o600); err != nil {
		t.Fatalf("写入测试模板失败: %v", err)
	}
	zhFile := filepath.Join(basePath, "zh-cn.json")
	enFile := filepath.Join(basePath, "en-us.json")
	if err := os.WriteFile(zhFile, []byte(`{"welcome":"你好"}`), 0o600); err != nil {
		t.Fatalf("写入中文语言包失败: %v", err)
	}
	if err := os.WriteFile(enFile, []byte(`{"welcome":"Hello"}`), 0o600); err != nil {
		t.Fatalf("写入英文语言包失败: %v", err)
	}

	app := NewAppUninitialized(basePath)
	t.Cleanup(func() { _ = app.Close() })
	if err := app.lang.Load(zhFile, "zh-cn"); err != nil {
		t.Fatalf("加载中文语言包失败: %v", err)
	}
	if err := app.lang.Load(enFile, "en-us"); err != nil {
		t.Fatalf("加载英文语言包失败: %v", err)
	}
	manager := view.NewView(nil, map[string]interface{}{
		"view_path":   viewPath,
		"view_suffix": "html",
		"cache":       true,
	})
	if err := manager.SetDriver(viewDriver.NewGoTemplate()); err != nil {
		t.Fatalf("安装模板驱动失败: %v", err)
	}
	if err := manager.SetFuncMap(map[string]interface{}{
		"lang": func(key string) string { return app.lang.Get(key, nil, "") },
	}); err != nil {
		t.Fatalf("注册模板语言函数失败: %v", err)
	}
	app.view = manager

	const workers = 64
	start := make(chan struct{})
	errCh := make(chan string, workers)
	var waitGroup sync.WaitGroup
	for index := 0; index < workers; index++ {
		language := "zh-cn"
		expected := "你好"
		if index%2 == 1 {
			language = "en-us"
			expected = "Hello"
		}
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			request := frameworkContext.MustNewRequest(httptest.NewRequest(http.MethodGet, "http://example.com/", nil))
			request.Set(LangRequestKey, language)
			controller := &Controller{App: app, Request: request}
			<-start
			if actual := controller.View("welcome"); actual != expected {
				errCh <- language + ":" + actual
			}
		}()
	}
	close(start)
	waitGroup.Wait()
	close(errCh)
	for result := range errCh {
		t.Errorf("请求语言模板渲染错误: %s", result)
	}
	if fallback, err := manager.Fetch("welcome", nil); err != nil || fallback != "你好" {
		t.Fatalf("请求级函数不得污染全局默认语言: content=%q err=%v", fallback, err)
	}
}

type controllerDebugViewDriver struct{}

func (d *controllerDebugViewDriver) Config(map[string]interface{}) error { return nil }

func (d *controllerDebugViewDriver) Fetch(name string, _ map[string]interface{}) (string, error) {
	return name, nil
}

func (d *controllerDebugViewDriver) Display(writer io.Writer, name string, _ map[string]interface{}) error {
	_, err := io.WriteString(writer, name)
	return err
}

func (d *controllerDebugViewDriver) Exists(string) (bool, error) { return true, nil }

func (d *controllerDebugViewDriver) SetFuncMap(map[string]interface{}) error { return nil }

// TestControllerRequestDebugIsolation 验证控制器把缓存和模板记录显式写入当前请求 collector。
func TestControllerRequestDebugIsolation(t *testing.T) {
	rootCache := cache.NewCache(nil, cacheDriver.NewMemory())
	rootView := view.NewView(nil, nil)
	if err := rootView.SetDriver(&controllerDebugViewDriver{}); err != nil {
		t.Fatalf("安装控制器测试视图驱动失败: %v", err)
	}
	app := &App{cache: rootCache, view: rootView}

	collectorA := debug.NewRequestDebug(true)
	collectorB := debug.NewRequestDebug(true)
	controllerA := newDebugTestController(app, collectorA)
	controllerB := newDebugTestController(app, collectorB)

	if output := controllerA.View("controller-a"); output != "controller-a" {
		t.Fatalf("请求 A 控制器视图输出错误: %q", output)
	}
	if err := controllerA.RequestCache().Set("controller-cache-a", true, time.Minute); err != nil {
		t.Fatalf("请求 A 控制器缓存写入失败: %v", err)
	}
	if output := controllerB.Fetch("controller-b"); output != "controller-b" {
		t.Fatalf("请求 B 控制器视图输出错误: %q", output)
	}
	if value, found, err := controllerB.RequestCache().Get("controller-cache-a"); err != nil || !found || value != true {
		t.Fatalf("请求 facade 应共享根缓存状态: value=%#v found=%t err=%v", value, found, err)
	}
	if err := rootCache.Set("root-cache", true, 0); err != nil {
		t.Fatalf("根缓存写入失败: %v", err)
	}

	if files := controllerDebugFiles(collectorA); !reflect.DeepEqual(files, []string{"controller-a"}) {
		t.Fatalf("请求 A 模板记录隔离错误: %#v", files)
	}
	if files := controllerDebugFiles(collectorB); !reflect.DeepEqual(files, []string{"controller-b"}) {
		t.Fatalf("请求 B 模板记录隔离错误: %#v", files)
	}
	keysA := controllerDebugCacheKeys(collectorA)
	keysB := controllerDebugCacheKeys(collectorB)
	if !keysA["controller-cache-a"] || keysA["root-cache"] {
		t.Fatalf("请求 A 缓存记录隔离错误: %#v", keysA)
	}
	if !keysB["controller-cache-a"] || keysB["root-cache"] {
		t.Fatalf("请求 B 缓存记录隔离错误: %#v", keysB)
	}
}

func TestLegacyControllerDebugKeyDoesNotBindCollector(t *testing.T) {
	if DebugRequestKey != "_debug" {
		t.Fatalf("兼容调试键的字符串值发生变化: %q", DebugRequestKey)
	}
	request := frameworkContext.MustNewRequest(httptest.NewRequest(http.MethodGet, "http://example.com", nil))
	legacy := debug.NewRequestDebug(true)
	request.Set(DebugRequestKey, legacy)
	if got := debug.FromRequest(request); got != nil {
		t.Fatalf("旧业务字符串键不应绑定请求 collector，实际为 %#v", got)
	}
	if got := request.GetData(DebugRequestKey); got != legacy {
		t.Fatalf("旧字符串键应仍可保存业务值，实际为 %#v", got)
	}
}

// TestControllerRequestCacheNilBoundaries 验证无 App/Cache 时的安全边界。
func TestControllerRequestCacheNilBoundaries(t *testing.T) {
	var controller *Controller
	if requestCache := controller.RequestCache(); requestCache != nil {
		t.Fatalf("空控制器不应返回请求缓存，实际为 %#v", requestCache)
	}
	controller = &Controller{}
	if requestCache := controller.RequestCache(); requestCache != nil {
		t.Fatalf("无 App 控制器不应返回请求缓存，实际为 %#v", requestCache)
	}
	controller.App = &App{}
	if requestCache := controller.RequestCache(); requestCache != nil {
		t.Fatalf("无根缓存控制器不应返回请求缓存，实际为 %#v", requestCache)
	}
}

// TestAppRootCacheAndViewDoNotCollectRequestData 验证应用根服务只提供共享能力，不再保存跨请求调试数据。
func TestAppRootCacheAndViewDoNotCollectRequestData(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	// 测试配置显式使用 app/view，因此模板也应写入该目录；根 view
	// 只在没有显式 view_path 时参与 ThinkPHP 的默认目录回退。
	viewPath := filepath.Join(basePath, "app", "view")
	if err := os.MkdirAll(viewPath, 0o755); err != nil {
		t.Fatalf("创建测试视图目录失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(viewPath, "root.html"), []byte("root-view"), 0o600); err != nil {
		t.Fatalf("写入测试模板失败: %v", err)
	}

	app := mustBuildTestApp(t, basePath)
	t.Cleanup(func() { _ = app.Close() })
	if err := app.StartupError(); err != nil {
		t.Fatalf("初始化测试应用失败: %v", err)
	}
	app.debug.Enabled = true
	if err := app.cache.Set("root-cache", true, 0); err != nil {
		t.Fatalf("应用根缓存写入失败: %v", err)
	}
	var output strings.Builder
	if err := app.view.Render(&output, "root", nil); err != nil {
		t.Fatalf("应用根视图渲染失败: %v", err)
	}
	if output.String() != "root-view" {
		t.Fatalf("应用根视图输出错误: %q", output.String())
	}

	info := app.debug.GetInfo()
	if entries := info["cache"].([]map[string]interface{}); len(entries) != 0 {
		t.Fatalf("应用根缓存不得写入配置级 Debug，实际为 %#v", entries)
	}
	if files := info["files"].([]string); len(files) != 0 {
		t.Fatalf("应用根视图不得写入配置级 Debug，实际为 %#v", files)
	}
}

func newDebugTestController(app *App, collector *debug.Debug) *Controller {
	request := frameworkContext.MustNewRequest(httptest.NewRequest(http.MethodGet, "http://example.com", nil))
	debug.AttachToRequest(request, collector)
	return &Controller{App: app, Request: request}
}

func controllerDebugFiles(collector *debug.Debug) []string {
	return collector.GetInfo()["files"].([]string)
}

func controllerDebugCacheKeys(collector *debug.Debug) map[string]bool {
	keys := make(map[string]bool)
	for _, entry := range collector.GetInfo()["cache"].([]map[string]interface{}) {
		key, _ := entry["key"].(string)
		keys[key] = true
	}
	return keys
}
