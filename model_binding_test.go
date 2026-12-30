package framework

import (
	"context"
	"errors"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	frameworkContext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/db"
)

type automaticUserModel struct {
	*db.Model
}

type AutomaticConfiguredBase struct {
	*db.Model
	configurationCount int
}

func (base *AutomaticConfiguredBase) ConfigureModel(model *db.Model) error {
	base.configurationCount++
	model.Table("inherited_users")
	return nil
}

type inheritedAutomaticModel struct {
	*AutomaticConfiguredBase
}

type automaticModelContextKey struct{}

type automaticModelConnection struct {
	initTestConnection
	marker string
}

func (connection *automaticModelConnection) Select(ctx context.Context, request db.SelectRequest) ([]map[string]interface{}, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return []map[string]interface{}{{
		"id":      1,
		"marker":  connection.marker,
		"context": ctx.Value(automaticModelContextKey{}),
		"table":   request.Table(),
	}}, nil
}

func newAutomaticModelApp(t *testing.T, marker string) *App {
	t.Helper()
	app := NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })
	if err := app.RegisterModel("User", &automaticUserModel{}); err != nil {
		t.Fatalf("注册模型失败: %v", err)
	}
	database := db.NewDB(&automaticModelConnection{marker: marker})
	t.Cleanup(func() { _ = database.Close() })
	if err := app.Instance(string(ServiceDB), database); err != nil {
		t.Fatalf("绑定数据库失败: %v", err)
	}
	if err := app.initializeModelBindings(); err != nil {
		t.Fatalf("装配模型失败: %v", err)
	}
	return app
}

// TestAutomaticModelResolutionCreatesIndependentInstances 验证模型自动初始化且每次解析保持独立状态。
func TestAutomaticModelResolutionCreatesIndependentInstances(t *testing.T) {
	app := newAutomaticModelApp(t, "first")
	first, err := ResolveModel[*automaticUserModel](app)
	if err != nil || first == nil || first.Model == nil {
		t.Fatalf("模型未自动构造: model=%v err=%v", first, err)
	}
	secondValue, err := app.Make("model.User")
	if err != nil {
		t.Fatalf("按注册名解析模型失败: %v", err)
	}
	second, ok := secondValue.(*automaticUserModel)
	if !ok || second == first || second.Model == first.Model {
		t.Fatal("模型与基础模型必须每次独立创建")
	}
	first.Table("changed_users")
	row, err := second.FindMap()
	if err != nil || row["table"] != "automatic_user_model" || row["marker"] != "first" {
		t.Fatalf("模型查询或实例隔离失败: row=%v err=%v", row, err)
	}
	if !app.HasModelType(reflect.TypeOf(first)) {
		t.Fatal("注册类型应可供控制器动作识别")
	}
}

// TestAutomaticModelRequestContextAndCleanup 验证请求最新上下文传入查询且清理后禁止继续解析。
func TestAutomaticModelRequestContextAndCleanup(t *testing.T) {
	app := newAutomaticModelApp(t, "request")
	scope, err := app.NewScope()
	if err != nil {
		t.Fatal(err)
	}
	request := frameworkContext.MustNewRequest(httptest.NewRequest("GET", "/", nil), frameworkContext.WithServiceScope(scope, scope))
	t.Cleanup(func() { _ = request.Cleanup() })
	updated := context.WithValue(request.Context(), automaticModelContextKey{}, "middleware")
	*request.Raw() = *request.Raw().WithContext(updated)
	model, err := ResolveModel[*automaticUserModel](request)
	if err != nil {
		t.Fatalf("请求模型解析失败: %v", err)
	}
	row, err := model.FindMap()
	if err != nil || row["context"] != "middleware" {
		t.Fatalf("中间件更新后的上下文丢失: row=%v err=%v", row, err)
	}
	activeContext, stop := context.WithCancel(updated)
	*request.Raw() = *request.Raw().WithContext(activeContext)
	cancelable, err := ResolveModel[*automaticUserModel](request)
	if err != nil {
		t.Fatal(err)
	}
	stop()
	if _, err := cancelable.FindMap(); !errors.Is(err, context.Canceled) {
		t.Fatalf("已经解析的模型必须遵守随后发生的请求取消: %v", err)
	}
	canceled, cancel := context.WithCancel(updated)
	cancel()
	if _, err := scope.MakeContext(canceled, "model.User"); !errors.Is(err, context.Canceled) {
		t.Fatalf("取消请求必须拒绝解析: %v", err)
	}
	if err := request.Cleanup(); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveModel[*automaticUserModel](request); !errors.Is(err, frameworkContext.ErrRequestServiceScopeUnavailable) {
		t.Fatalf("已清理请求不得解析模型: %v", err)
	}
}

// TestAutomaticModelApplicationsAndConcurrentRequests 验证同名模型分别使用所属应用数据库且并发请求上下文互不串用。
func TestAutomaticModelApplicationsAndConcurrentRequests(t *testing.T) {
	apps := []*App{newAutomaticModelApp(t, "index"), newAutomaticModelApp(t, "admin")}
	var workers sync.WaitGroup
	for index, app := range apps {
		for worker := 0; worker < 12; worker++ {
			workers.Add(1)
			go func(app *App, applicationIndex, workerIndex int) {
				defer workers.Done()
				ctx := context.WithValue(context.Background(), automaticModelContextKey{}, workerIndex)
				instance, err := app.MakeContext(ctx, "model.User")
				if err != nil {
					t.Errorf("并发解析失败: %v", err)
					return
				}
				row, err := instance.(*automaticUserModel).FindMap()
				if err != nil || row["context"] != workerIndex || row["marker"] != []string{"index", "admin"}[applicationIndex] {
					t.Errorf("应用或请求状态串用: row=%v err=%v", row, err)
				}
			}(app, index, worker)
		}
	}
	workers.Wait()
}

// TestAutomaticModelDatabaseResolutionStaysLazy 验证装配不会触发数据库工厂且模型解析使用当次连接绑定。
func TestAutomaticModelDatabaseResolutionStaysLazy(t *testing.T) {
	app := NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })
	if err := app.RegisterModel("User", &automaticUserModel{}); err != nil {
		t.Fatal(err)
	}
	var connections atomic.Int32
	database := db.NewDB(&automaticModelConnection{marker: "lazy"})
	t.Cleanup(func() { _ = database.Close() })
	if err := app.bindDeferredManagedService(string(ServiceDB), func() (*db.DB, error) {
		connections.Add(1)
		return database, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := app.initializeModelBindings(); err != nil {
		t.Fatal(err)
	}
	if connections.Load() != 0 {
		t.Fatal("模型工厂装配不应提前连接数据库")
	}
	if _, err := ResolveModel[*automaticUserModel](app); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveModel[*automaticUserModel](app); err != nil {
		t.Fatal(err)
	}
	if connections.Load() != 1 {
		t.Fatalf("数据库工厂执行次数错误: %d", connections.Load())
	}
	replacement := db.NewDB(&automaticModelConnection{marker: "replacement"})
	t.Cleanup(func() { _ = replacement.Close() })
	if err := app.Instance(string(ServiceDB), replacement); err != nil {
		t.Fatal(err)
	}
	model, err := ResolveModel[*automaticUserModel](app)
	if err != nil {
		t.Fatal(err)
	}
	row, err := model.FindMap()
	if err != nil || row["marker"] != "replacement" {
		t.Fatalf("模型工厂捕获了旧数据库: row=%v err=%v", row, err)
	}
}

// TestAutomaticModelPreservesSchemaAndControllerRegistrations 验证模型名称空间与控制器及普通元数据类型兼容。
func TestAutomaticModelPreservesSchemaAndControllerRegistrations(t *testing.T) {
	app := NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })
	if err := app.RegisterModel("User", &automaticUserModel{}); err != nil {
		t.Fatal(err)
	}
	if err := app.RegisterModel("Schema", &discoveredAlphaModel{}); err != nil {
		t.Fatal(err)
	}
	controller := &struct{ Name string }{Name: "controller"}
	if err := app.Instance("User", controller); err != nil {
		t.Fatal(err)
	}
	if err := app.initializeModelBindings(); err != nil {
		t.Fatal(err)
	}
	if app.Get("User") != controller || len(app.RegisteredModelTypes()) != 2 || app.Has("model.Schema") {
		t.Fatal("自动模型绑定破坏控制器或普通 schema 注册")
	}
	if _, err := ResolveModel[*discoveredAlphaModel](app); err == nil {
		t.Fatal("普通元数据类型不能自动解析成 ORM 模型")
	}
	if _, err := ResolveModel[automaticUserModel](app); err == nil {
		t.Fatal("泛型模型必须使用结构体指针")
	}
}

// TestAutomaticModelFailuresRemainVisible 验证缺失数据库、服务捕获和注册冲突不会被默认值掩盖。
func TestAutomaticModelFailuresRemainVisible(t *testing.T) {
	app := newAutomaticModelApp(t, "first")
	if err := app.Bind("singleton.model", func(container *Container) (interface{}, error) {
		return ResolveModel[*automaticUserModel](container)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Make("singleton.model"); !errors.Is(err, ErrScopedDependencyCaptured) {
		t.Fatalf("单例不得捕获操作级模型: %v", err)
	}
	//lint:ignore SA1012 此处专门验证空上下文被拒绝，不能用有效上下文替代错误输入。
	if _, err := app.MakeContext(nil, "model.User"); !errors.Is(err, ErrInvalidContainerResolutionContext) {
		t.Fatalf("nil 上下文必须报错: %v", err)
	}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveModel[*automaticUserModel](app); !errors.Is(err, ErrApplicationClosed) {
		t.Fatalf("已关闭应用必须拒绝模型解析: %v", err)
	}
	missing := NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = missing.Close() })
	if err := missing.RegisterModel("User", &automaticUserModel{}); err != nil {
		t.Fatal(err)
	}
	if err := missing.initializeModelBindings(); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveModel[*automaticUserModel](missing); err == nil {
		t.Fatal("数据库缺失必须在模型解析时报告")
	}
	conflict := NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = conflict.Close() })
	if err := conflict.RegisterModel("User", &automaticUserModel{}); err != nil {
		t.Fatal(err)
	}
	if err := conflict.Instance("model.User", "existing"); err != nil {
		t.Fatal(err)
	}
	if err := conflict.initializeModelBindings(); !errors.Is(err, ErrDuplicateRegistration) {
		t.Fatalf("模型工厂不得覆盖显式服务绑定: %v", err)
	}
}

// TestAutomaticModelPromotedConfigurationUsesIndependentBase 验证提升的配置方法收到已分配且逐实例独立的嵌入接收器。
func TestAutomaticModelPromotedConfigurationUsesIndependentBase(t *testing.T) {
	app := NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })
	if err := app.RegisterModel("Inherited", &inheritedAutomaticModel{}); err != nil {
		t.Fatal(err)
	}
	database := db.NewDB(&automaticModelConnection{marker: "inherited"})
	t.Cleanup(func() { _ = database.Close() })
	if err := app.Instance(string(ServiceDB), database); err != nil {
		t.Fatal(err)
	}
	if err := app.initializeModelBindings(); err != nil {
		t.Fatal(err)
	}
	first, err := ResolveModel[*inheritedAutomaticModel](app)
	if err != nil {
		t.Fatalf("继承模型配置方法未获得可用接收器: %v", err)
	}
	second, err := ResolveModel[*inheritedAutomaticModel](app)
	if err != nil {
		t.Fatal(err)
	}
	if first.AutomaticConfiguredBase == nil || second.AutomaticConfiguredBase == nil || first.AutomaticConfiguredBase == second.AutomaticConfiguredBase {
		t.Fatal("每个模型应分配独立的配置基类")
	}
	if first.configurationCount != 1 || second.configurationCount != 1 {
		t.Fatalf("每个实例的配置方法应仅执行一次: first=%d second=%d", first.configurationCount, second.configurationCount)
	}
	first.configurationCount++
	if second.configurationCount != 1 {
		t.Fatal("配置基类字段不能跨模型共享")
	}
	row, err := second.FindMap()
	if err != nil || row["table"] != "inherited_users" {
		t.Fatalf("提升的模型配置未进入查询: row=%v err=%v", row, err)
	}
}

type AutomaticModelBase struct {
	*db.Model
}

type nestedAutomaticModel struct {
	*AutomaticModelBase
}

func (*nestedAutomaticModel) ConfigureModel(model *db.Model) error {
	model.Table("configured_users")
	return nil
}

type recursiveSchemaModel struct {
	//lint:ignore U1000 此匿名字段由模型反射遍历，用于验证递归嵌入不会导致无限递归。
	*recursiveSchemaModel
}

type AlternateAutomaticModelBase struct {
	*db.Model
}

type duplicateAutomaticModelBase struct {
	*AutomaticModelBase
	*AlternateAutomaticModelBase
}

type duplicateAutomaticModelColumn struct {
	*db.Model
	First  string `thinkgo:"same"`
	Second string `thinkgo:"same"`
}

type privateAutomaticModelBase struct {
	*db.Model
}

type inaccessibleAutomaticModel struct {
	*privateAutomaticModelBase
}

type ignoredAutomaticModelBase struct {
	*AutomaticModelBase `thinkgo:"-"`
}

type copiedAutomaticModelBase struct {
	db.Model
}

type fixedModelResolver struct {
	value interface{}
	err   error
}

func (resolver fixedModelResolver) Make(string, ...interface{}) (interface{}, error) {
	return resolver.value, resolver.err
}

// TestAutomaticModelNestedConfigurationAndOptions 验证继承模型独立初始化，配置钩子及失败选项都会生效。
func TestAutomaticModelNestedConfigurationAndOptions(t *testing.T) {
	app := NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })
	if err := app.RegisterModel("Nested", &nestedAutomaticModel{}); err != nil {
		t.Fatal(err)
	}
	if err := app.RegisterModel("Schema", &recursiveSchemaModel{}); err != nil {
		t.Fatal(err)
	}
	database := db.NewDB(&automaticModelConnection{marker: "nested"})
	t.Cleanup(func() { _ = database.Close() })
	if err := app.Instance(string(ServiceDB), database); err != nil {
		t.Fatal(err)
	}
	if err := app.initializeModelBindings(); err != nil {
		t.Fatal(err)
	}
	first, err := ResolveModel[*nestedAutomaticModel](app)
	if err != nil || first.AutomaticModelBase == nil || first.Model == nil {
		t.Fatalf("嵌套模型没有初始化: model=%v err=%v", first, err)
	}
	second, err := ResolveModel[*nestedAutomaticModel](app)
	if err != nil || second.AutomaticModelBase == first.AutomaticModelBase || second.Model == first.Model {
		t.Fatalf("嵌套模型共享了可变实例: %v", err)
	}
	row, err := first.FindMap()
	if err != nil || row["table"] != "configured_users" {
		t.Fatalf("模型配置钩子未执行: row=%v err=%v", row, err)
	}
	expected := errors.New("业务模型选项失败")
	if _, err := ResolveModel[*nestedAutomaticModel](app, func(*db.Model) error { return expected }); !errors.Is(err, expected) {
		t.Fatalf("构造选项错误必须保留: %v", err)
	}
	if _, err := ResolveModel[*nestedAutomaticModel](app, db.WithModelTransaction(nil)); !errors.Is(err, db.ErrInvalidTransaction) {
		t.Fatalf("无效事务必须传递到模型核心: %v", err)
	}
	if app.HasModelType(reflect.TypeOf((*recursiveSchemaModel)(nil))) || app.Has("model.Schema") {
		t.Fatal("递归普通类型不能成为自动 ORM 模型")
	}
}

// TestAutomaticModelExactTypeValidation 验证泛型边界拒绝不合法类型、错误解析结果与缺少解析器。
func TestAutomaticModelExactTypeValidation(t *testing.T) {
	for _, target := range []reflect.Type{nil, reflect.TypeOf(""), reflect.TypeOf((*string)(nil)), reflect.TypeOf(&struct{}{})} {
		if _, err := ResolveModelType(fixedModelResolver{}, target); !errors.Is(err, db.ErrInvalidModel) {
			t.Errorf("非法模型类型 %v 未被拒绝: %v", target, err)
		}
	}
	for _, result := range []interface{}{nil, (*automaticUserModel)(nil), "wrong", &discoveredAlphaModel{}} {
		if _, err := ResolveModel[*automaticUserModel](fixedModelResolver{value: result}); !errors.Is(err, ErrServiceTypeMismatch) {
			t.Errorf("错误模型结果 %T 未被拒绝: %v", result, err)
		}
	}
	if _, err := ResolveModel[*automaticUserModel](nil); !errors.Is(err, ErrServiceUnavailable) {
		t.Fatalf("nil 模型解析器未被拒绝: %v", err)
	}
	var nilApp *App
	if nilApp.HasModelType(reflect.TypeOf((*automaticUserModel)(nil))) {
		t.Fatal("nil 应用不能提供模型类型")
	}
}

// TestAutomaticModelNativeApplicationIsolation 验证原生多应用装配后的同名模型分别解析各应用数据库。
func TestAutomaticModelNativeApplicationIsolation(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	writeNativeApplicationConfig(t, basePath, "index", "index")
	writeNativeApplicationConfig(t, basePath, "admin", "admin")
	project := newAppWithOptions(true, basePath)
	t.Cleanup(func() { _ = project.Close() })
	loader := func(current *App) error { return current.RegisterModel("User", &automaticUserModel{}) }
	if err := project.RegisterApplications(func(*App) error { return nil },
		ApplicationDefinition{Name: "index", Register: loader},
		ApplicationDefinition{Name: "admin", Register: loader},
	); err != nil {
		t.Fatal(err)
	}
	applications, err := project.BuildApplications()
	if err != nil {
		t.Fatal(err)
	}
	for name, app := range applications {
		if err := app.Initialize(); err != nil {
			t.Fatalf("初始化应用 %s 失败: %v", name, err)
		}
		database := db.NewDB(&automaticModelConnection{marker: name})
		t.Cleanup(func() { _ = database.Close() })
		if err := app.Instance(string(ServiceDB), database); err != nil {
			t.Fatal(err)
		}
	}
	for name, app := range applications {
		model, err := ResolveModel[*automaticUserModel](app)
		if err != nil {
			t.Fatal(err)
		}
		row, err := model.FindMap()
		if err != nil || row["marker"] != name {
			t.Fatalf("应用 %s 使用了其它应用模型连接: row=%v err=%v", name, row, err)
		}
	}
}

// TestContainerResolutionContextPreservesCancellationSemantics 验证容器传递取消状态而不代替服务决定中止。
func TestContainerResolutionContextPreservesCancellationSemantics(t *testing.T) {
	container := NewContainer()
	container.BindFactory("inner", func(current *Container) context.Context { return current.Context() })
	container.BindFactory("outer", func(current *Container) (interface{}, error) { return current.Make("inner") })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := container.MakeContext(ctx, "outer")
	if err != nil || result != ctx || result.(context.Context).Err() != context.Canceled {
		t.Fatalf("取消状态应完整传递给工厂: result=%v err=%v", result, err)
	}
	if container.Context().Err() != nil {
		t.Fatal("一次解析上下文不能污染根容器")
	}
	var absent *Container
	if absent.Context() == nil {
		t.Fatal("空容器应提供安全后台上下文")
	}
	if _, err := absent.MakeContext(context.Background(), "inner"); !errors.Is(err, ErrServiceUnavailable) {
		t.Fatalf("空容器错误不正确: %v", err)
	}
	var absentScope *ContainerScope
	if _, err := absentScope.MakeContext(context.Background(), "inner"); !errors.Is(err, ErrContainerScopeClosed) {
		t.Fatalf("空作用域错误不正确: %v", err)
	}
	scope := container.NewScope()
	if err := scope.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := scope.MakeContext(context.Background(), "inner"); !errors.Is(err, ErrContainerScopeClosed) {
		t.Fatalf("已关闭作用域不应解析服务: %v", err)
	}
}

// TestAutomaticModelAssemblyValidatesBeforePublishing 验证结构错误在装配时拒绝，且不会留下部分可用模型。
func TestAutomaticModelAssemblyValidatesBeforePublishing(t *testing.T) {
	for name, prototype := range map[string]interface{}{
		"duplicate_base":   &duplicateAutomaticModelBase{},
		"duplicate_column": &duplicateAutomaticModelColumn{},
		"private_base":     &inaccessibleAutomaticModel{},
		"ignored_base":     &ignoredAutomaticModelBase{},
		"copied_base":      &copiedAutomaticModelBase{},
	} {
		t.Run(name, func(t *testing.T) {
			app := NewAppUninitialized(t.TempDir())
			t.Cleanup(func() { _ = app.Close() })
			if err := app.RegisterModel("Valid", &automaticUserModel{}); err != nil {
				t.Fatal(err)
			}
			if err := app.RegisterModel("Invalid", prototype); err != nil {
				t.Fatal(err)
			}
			if err := app.initializeModelBindings(); !errors.Is(err, db.ErrInvalidModel) {
				t.Fatalf("结构无效的模型必须在装配时失败: %v", err)
			}
			if app.Has("model.Valid") || app.Has("model.Invalid") || app.HasModelType(reflect.TypeOf((*automaticUserModel)(nil))) {
				t.Fatal("装配失败后不应留下部分自动模型工厂")
			}
		})
	}
}

// TestContainerResolutionContextAvoidsWrapperAllocations 验证显式传递上下文不增加无依赖工厂的包装分配。
func TestContainerResolutionContextAvoidsWrapperAllocations(t *testing.T) {
	container := NewContainer()
	container.BindFactory("value", func() string { return "value" })
	plain := testing.AllocsPerRun(100, func() {
		if _, err := container.Make("value"); err != nil {
			t.Fatal(err)
		}
	})
	withContext := testing.AllocsPerRun(100, func() {
		if _, err := container.MakeContext(context.Background(), "value"); err != nil {
			t.Fatal(err)
		}
	})
	if withContext > plain {
		t.Fatalf("上下文解析增加了无用包装分配: 普通=%g 上下文=%g", plain, withContext)
	}
}

// TestAutomaticModelTypeLookupUsesApplicationIndex 验证动作依赖识别不在每个请求重新反射和拼接服务键。
func TestAutomaticModelTypeLookupUsesApplicationIndex(t *testing.T) {
	app := newAutomaticModelApp(t, "lookup")
	for _, target := range []reflect.Type{
		reflect.TypeOf((*automaticUserModel)(nil)),
		reflect.TypeOf((*discoveredAlphaModel)(nil)),
		nil,
	} {
		allocations := testing.AllocsPerRun(100, func() { app.HasModelType(target) })
		if allocations != 0 {
			t.Fatalf("模型类型 %v 的热路径识别产生了额外分配: %g", target, allocations)
		}
	}
	key, err := modelTypeServiceKey(reflect.TypeOf((*automaticUserModel)(nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Delete(key); err != nil {
		t.Fatal(err)
	}
	if app.HasModelType(reflect.TypeOf((*automaticUserModel)(nil))) {
		t.Fatal("类型索引不能绕过已删除的容器绑定")
	}
}
