package command

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
)

// TestDiscoveryCompilesControllerActions 在独立宿主中编译清单，并验证生成函数和请求实际走过的装配链。
func TestDiscoveryCompilesControllerActions(t *testing.T) {
	const module = "example.com/actions"
	base := t.TempDir()
	writeDiscoveryModuleFixture(t, base, module)
	sources, err := projectSources(module)
	if err != nil {
		t.Fatal(err)
	}
	for path, source := range sources {
		if strings.HasPrefix(filepath.ToSlash(path), "config/") {
			writeDiscoveryFixture(t, base, path, string(source))
		}
	}
	writeDiscoveryFixture(t, base, "app/index/controller/user.go", `package controller

import (
	"errors"
	"strings"
	framework "github.com/zhuhanxin0308/thinkgo/v3"
)

type BaseController struct{ framework.Controller }
func (*BaseController) Inherited(value string) string { return value }
type User struct{ BaseController; Count int }
type Customer = User
type privateID string
type privateError struct{}
func (*privateError) Error() string { return "业务失败" }
type mapError map[string]string
func (e mapError) Error() string { return e["message"] }
type valueError string
func (e valueError) Error() string { return string(e) }
type privateService interface { Text() string }
type generic[T any] struct{}
func (*generic[T]) View(item T) T { return item }
type Page = generic[string]
type failure = error

func (u *User) Touch() { u.Count++ }
func (User) Read(request *framework.Request, last, first privateID, page *int) string {
	if request == nil || page != nil { return "错误的注入或空指针" }
	return string(last) + "/" + string(first)
}
func (*User) Add(app *framework.App, prefix any, tags ...string) (string, failure) {
	if app == nil || prefix != nil { return "", errors.New("空接口或应用注入失败") }
	return strings.Join(tags, ","), nil
}
func (*User) Fail(yes bool) *privateError {
	if yes { return &privateError{} }
	return nil
}
func (*User) Pair() (int, *privateError) { return 1, nil }
func (*User) TypedNil() error { return (*privateError)(nil) }
func (*User) MapError() mapError { return nil }
func (*User) ValueError() (string, valueError) { return "result", "error" }
func (*User) Service(req *framework.Request, service privateService, id int) string { return service.Text() }
func (*User) Unnamed(string) {}
func (*User) Ignore(_ int) {}
func (*User) Unsupported(id int) (int, string) { return id, "" }
func (*User) More() (int, int, int) { return 1, 2, 3 }
func (*User) hidden() {}
`)
	writeDiscoveryFixture(t, base, "app/index/controller/v1/report/report.go", `package report
type User struct{}
func (*User) Filter(values ...int) int { return len(values) }
`)
	writeDiscoveryFixture(t, base, "app/index/route/app.go", `package route
import framework "github.com/zhuhanxin0308/thinkgo/v3"
func Load(route *framework.Route) { route.Get("read", "User@Read") }
`)
	app := &framework.App{BasePath: base}
	if err := RefreshControllerDiscovery(app); err != nil {
		t.Fatal(err)
	}
	if err := CheckControllerDiscovery(app); err != nil {
		t.Fatal(err)
	}
	source := readGeneratedDiscoverySource(t, base, "app/index/"+applicationDiscoveryFilename)
	if !strings.Contains(source, "ControllerActions:") || !strings.Contains(source, "(*applicationController.User).Read") ||
		strings.Contains(source, ".hidden") || strings.Contains(source, ".GetMiddleware") || strings.Contains(source, "privateID") {
		t.Fatalf("控制器动作清单缺失或包含不可引用的方法和类型：\n%s", source)
	}
	writeDiscoveryFixture(t, base, "controller_action_test.go", controllerActionHostTest)
	command := exec.Command("go", "test", "-mod=mod", "-count=1", ".")
	command.Dir = base
	command.Env = append(os.Environ(), "GOWORK=off")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("生成动作编译或执行失败：%v\n%s\n%s", err, output, source)
	}
	// 包中存在未解析类型时不能发布不完整的方法集，之前可编译的清单应保持原样。
	writeDiscoveryFixture(t, base, "app/index/controller/broken.go", "package controller\nfunc (*User) Broken(missing MissingType) {}\n")
	if err := RefreshControllerDiscovery(app); err == nil || !strings.Contains(err.Error(), "MissingType") {
		t.Fatalf("未解析的动作签名应返回类型检查错误：%v", err)
	}
	if got := readGeneratedDiscoverySource(t, base, "app/index/"+applicationDiscoveryFilename); got != source {
		t.Fatal("未通过类型检查的应用覆盖了原有清单")
	}
}

const controllerActionHostTest = `package main

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"

	"example.com/actions/app/index"
	"example.com/actions/app/index/controller"
	"example.com/actions/app/index/controller/v1/report"
	framework "github.com/zhuhanxin0308/thinkgo/v3"
	fwhttp "github.com/zhuhanxin0308/thinkgo/v3/http"
)

type service struct{}
func (service) Text() string { return "injected" }

func TestInvoke(t *testing.T) {
	app := framework.NewConsoleAppUninitialized(".")
	defer app.Close()
	if err := index.Definition().Register(app); err != nil { t.Fatal(err) }
	user := &controller.Customer{}
	check := func(receiver any, method string, names ...string) framework.ControllerAction {
		t.Helper()
		action, found := app.ControllerAction(reflect.TypeOf(receiver), method)
		if !found || !slices.Equal(action.ParameterNames, names) {
			t.Fatalf("%s 形参位置错误：%q", method, action.ParameterNames)
		}
		return action
	}
	check(user, "Read", "request", "last", "first", "page")
	dependency := check(user, "Service", "req", "service", "id")
	if value, err := dependency.Invoke(user, []reflect.Value{reflect.ValueOf((*framework.Request)(nil)), reflect.ValueOf(service{}), reflect.ValueOf(1)}); value != "injected" || err != nil {
		t.Fatalf("私有服务接口注入错误：%v，%v", value, err)
	}
	page := &controller.Page{}
	if value, err := check(page, "View", "item").Invoke(page, []reflect.Value{reflect.ValueOf("content")}); value != "content" || err != nil {
		t.Fatalf("实例化泛型别名调用失败：%v，%v", value, err)
	}
	check(user, "Unnamed", "")
	check(user, "Ignore", "_")
	if check(user, "Unsupported", "id").Invoke != nil || check(user, "More").Invoke != nil {
		t.Fatal("非法返回签名不能生成调用函数")
	}
	if result, err := check(user, "Touch").Invoke(user, nil); err != nil || result != nil || user.Count != 1 {
		t.Fatalf("无返回值动作错误：%v，%v", result, err)
	}
	if result, err := check(user, "Inherited", "value").Invoke(user, []reflect.Value{reflect.ValueOf("ok")}); result != "ok" || err != nil {
		t.Fatalf("嵌入控制器的提升方法错误：%v，%v", result, err)
	}
	add := check(user, "Add", "app", "prefix", "tags")
	result, err := add.Invoke(user, []reflect.Value{reflect.ValueOf(app), reflect.Zero(reflect.TypeFor[any]()), reflect.ValueOf([]string{"a", "b"})})
	if result != "a,b" || err != nil { t.Fatalf("变参错误：%v，%v", result, err) }
	nested := &report.User{}
	result, err = check(nested, "Filter", "values").Invoke(nested, []reflect.Value{reflect.ValueOf([]int(nil))})
	if result != 0 || err != nil { t.Fatalf("嵌套控制器错误：%v，%v", result, err) }
	for _, yes := range []bool{true, false} {
		result, err := check(user, "Fail", "yes").Invoke(user, []reflect.Value{reflect.ValueOf(yes)})
		if result != nil || (err != nil) != yes { t.Fatalf("具体错误返回值错误：%v，%v", result, err) }
	}
	if result, err := check(user, "Pair").Invoke(user, nil); result != 1 || err != nil { t.Fatalf("具体错误没有保留空值：%v，%v", result, err) }
	if _, err := check(user, "TypedNil").Invoke(user, nil); err == nil { t.Fatal("错误接口中有类型的空指针不能被抹除") }
	if _, err := check(user, "MapError").Invoke(user, nil); err != nil { t.Fatal("具体类型的空映射必须保留空值") }
	if value, err := check(user, "ValueError").Invoke(user, nil); value != "result" || err == nil || err.Error() != "error" {
		t.Fatalf("值类型错误没有传回：%v，%v", value, err)
	}
}

func TestNamedParameters(t *testing.T) {
	app := framework.NewConsoleAppUninitialized(".")
	defer app.Close()
	if err := registerApplications(app); err != nil { t.Fatal(err) }
	host, err := fwhttp.NewHttp(app)
	if err != nil { t.Fatal(err) }
	request := httptest.NewRequest(http.MethodGet, "http://localhost/index/read?first=A&last=B&aaa=bad", nil)
	response := httptest.NewRecorder()
	host.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Body.String() != "B/A" {
		t.Fatalf("请求形参绑定错误：%d %s", response.Code, response.Body.String())
	}
}
`
