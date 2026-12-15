package openapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/binding"
	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/route"
)

type handleInput struct {
	binding.Input
	ID   int    `path:"id" validate:"gt:0"`
	Name string `json:"name" validate:"required"`
}

type handleService struct{}

// TestHandleErrorStatuses 验证业务错误只作用于声明它的接口，并沿用框架的错误响应格式。
func TestHandleErrorStatuses(t *testing.T) {
	registry, err := NewRegistry(openapi3.Info{Title: "接口", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	router := route.NewRouter()
	update := Operation{Method: http.MethodPatch, Path: "/users/:id", OperationID: "update"}
	handler := func(handleInput) error { return nil }
	const firstInvalidStatus, customStatus = 600, 599
	for _, status := range []int{http.StatusOK, http.StatusFound, firstInvalidStatus} {
		update.ErrorStatuses = []int{status}
		if err := Handle(router, registry, update, handler); !errors.Is(err, ErrInvalidOperation) {
			t.Fatalf("接受非法错误码 %d: %v", status, err)
		}
	}
	update.ErrorStatuses = []int{http.StatusNotFound, http.StatusConflict, http.StatusBadRequest, http.StatusNotFound, customStatus}
	if err := Handle(router, registry, update, handler); err != nil {
		t.Fatal(err)
	}
	update.ErrorStatuses[0] = http.StatusForbidden
	if err := Handle(router, registry, Operation{Method: http.MethodGet, Path: "/users", OperationID: "list"}, func() []string { return nil }); err != nil {
		t.Fatal(err)
	}
	data, err := registry.JSON(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	document, err := openapi3.NewLoader().LoadFromData(data)
	if err != nil {
		t.Fatal(err)
	}
	responses := document.Paths.Value("/users/{id}").Patch.Responses
	if extra := responses.Status(customStatus); extra == nil || extra.Value.Description == nil || *extra.Value.Description != "HTTP 599" {
		t.Fatal("自定义错误没有可读的状态描述")
	}
	for _, status := range []int{http.StatusNotFound, http.StatusConflict, http.StatusBadRequest} {
		response := responses.Status(status)
		if response == nil || response.Value == nil || response.Value.Description == nil || *response.Value.Description != http.StatusText(status) {
			t.Fatalf("错误响应 %d 缺失或描述错误", status)
		}
		if response.Value.Content["application/json"] == nil || response.Value.Content["text/plain"] == nil {
			t.Fatalf("错误响应 %d 丢失内容类型", status)
		}
	}
	if responses.Status(http.StatusForbidden) != nil || document.Paths.Value("/users").Get.Responses.Status(http.StatusNotFound) != nil {
		t.Fatal("接口之间的错误声明互相污染")
	}
}

// TestHandlePreservesDistinctTrailingSlashContracts 验证同一方法的两个严格路径分别进入文档和覆盖检查。
func TestHandlePreservesDistinctTrailingSlashContracts(t *testing.T) {
	registry, err := NewRegistry(openapi3.Info{Title: "接口", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	router := route.NewRouter()
	paths := []Operation{
		{Method: http.MethodPost, Path: "/api/users/:id", OperationID: "user"},
		{Method: http.MethodPost, Path: "/api/users/:id/", OperationID: "userDirectory"},
	}
	for _, operation := range paths {
		if err := Handle(router, registry, operation, func(handleInput) {}); err != nil {
			t.Fatalf("注册 %s: %v", operation.Path, err)
		}
	}
	if err := registry.ValidateRouter(router, "/api"); err != nil {
		t.Fatal(err)
	}
	document, err := registry.JSON(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := openapi3.NewLoader().LoadFromData(document)
	if err != nil {
		t.Fatal(err)
	}
	for _, operation := range paths {
		path := strings.Replace(operation.Path, ":id", "{id}", 1)
		item := parsed.Paths.Value(path)
		if item == nil || item.Post == nil || item.Post.OperationID != operation.OperationID {
			t.Errorf("文档路径 %q 应对应 %s", path, operation.OperationID)
		}
	}
}

// TestValidateRouterDistinguishesTrailingSlash 验证普通路径的文档无法替代带尾斜杠的实际路由。
func TestValidateRouterDistinguishesTrailingSlash(t *testing.T) {
	registry, err := NewRegistry(openapi3.Info{Title: "接口", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(http.MethodGet, "/api/docs", validOperation("docs")); err != nil {
		t.Fatal(err)
	}
	router := route.NewRouter()
	if _, err := router.Get("/api/docs/", "Docs@Show"); err != nil {
		t.Fatal(err)
	}
	if err := registry.ValidateRouter(router, "/api"); !errors.Is(err, ErrRouteCoverage) {
		t.Fatalf("文档与实际路由末尾斜杠不一致时应报告覆盖错误: %v", err)
	}
}

// TestHandleDerivesContractFromActualCallback 验证真实签名、分组路径和元信息共同生成契约。
func TestHandleDerivesContractFromActualCallback(t *testing.T) {
	registry, _ := NewRegistry(openapi3.Info{Title: "接口", Version: "1"})
	router := route.NewRouter()
	metadata := Operation{Method: http.MethodPost, Path: "/users/:id", OperationID: "create", SuccessStatus: http.StatusCreated, Tags: []string{"用户"}, Summary: "创建用户"}
	if err := router.Group("/api", func(group *route.Group) error {
		return Handle(group, registry, metadata, func(input *handleInput, service *handleService, request *fwcontext.Request) (typedResponse, error) {
			return typedResponse{ID: input.ID, Name: input.Name}, nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	metadata.Tags[0] = "已修改"
	if err := registry.ValidateRouter(router, "/api"); err != nil {
		t.Fatal(err)
	}
	encoded, err := registry.JSON(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	loader := openapi3.NewLoader()
	document, err := loader.LoadFromData(encoded)
	if err != nil {
		t.Fatal(err)
	}
	operation := document.Paths.Value("/api/users/{id}").Post
	if operation.Tags[0] != "用户" || operation.Summary != "创建用户" || operation.Responses.Status(http.StatusCreated) == nil || operation.Parameters[0].Value.Name != "id" {
		t.Fatalf("签名契约错误: %s", encoded)
	}
}

// TestHandleRejectsMismatchWithoutPartialRegistration 验证错误定义不会占用路径、操作名或组件。
func TestHandleRejectsMismatchWithoutPartialRegistration(t *testing.T) {
	cases := []struct {
		name    string
		path    string
		status  int
		handler any
	}{
		{"缺少路径字段", "/users/:other", http.StatusOK, func(handleInput) typedResponse { return typedResponse{} }},
		{"多余路径字段", "/users", http.StatusOK, func(handleInput) typedResponse { return typedResponse{} }},
		{"标量参数", "/users/:id", http.StatusOK, func(int) typedResponse { return typedResponse{} }},
		{"重复请求", "/users/:id", http.StatusOK, func(handleInput, *handleInput) typedResponse { return typedResponse{} }},
		{"动态返回", "/users", http.StatusOK, func() any { return nil }},
		{"原始响应", "/users", http.StatusOK, func() *fwcontext.Response { return nil }},
		{"无内容状态携带返回值", "/users", http.StatusNoContent, func() typedResponse { return typedResponse{} }},
		{"非法状态", "/users", http.StatusBadRequest, func() typedResponse { return typedResponse{} }},
		{"字符串处理器", "/users", http.StatusOK, "Users@Read"},
		{"空函数", "/users", http.StatusOK, (func() typedResponse)(nil)},
		{"可变参数", "/users", http.StatusOK, func(...string) typedResponse { return typedResponse{} }},
		{"花括号路径", "/users/{id}", http.StatusOK, func(handleInput) typedResponse { return typedResponse{} }},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			registry, _ := NewRegistry(openapi3.Info{Title: "接口", Version: "1"})
			router := route.NewRouter()
			metadata := Operation{Method: http.MethodGet, Path: test.path, OperationID: "read", SuccessStatus: test.status}
			if err := Handle(router, registry, metadata, test.handler); err == nil {
				t.Fatal("错误契约未被拒绝")
			}
			if len(registry.operations) != 0 || len(registry.document.Components.Schemas) != 0 {
				t.Fatal("失败留下了契约")
			}
			metadata.Path = "/users"
			metadata.SuccessStatus = http.StatusOK
			if err := Handle(router, registry, metadata, func() typedResponse { return typedResponse{} }); err != nil {
				t.Fatalf("失败占用了注册状态: %v", err)
			}
			if err := registry.ValidateRouter(router, "/"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestHandleFreezingAndConflicts 验证路由、组件及 operationId 冲突均保持两边状态一致。
func TestHandleFreezingAndConflicts(t *testing.T) {
	registry, _ := NewRegistry(openapi3.Info{Title: "接口", Version: "1"})
	router := route.NewRouter()
	metadata := Operation{Method: http.MethodGet, Path: "/one", OperationID: "read"}
	handler := func() typedResponse { return typedResponse{} }
	if err := Handle(router, registry, metadata, handler); err != nil {
		t.Fatal(err)
	}
	metadata.Path = "/two"
	if err := Handle(router, registry, metadata, handler); !errors.Is(err, ErrDuplicateOperationID) {
		t.Fatalf("重复操作错误: %v", err)
	}
	metadata.OperationID = "readTwo"
	if err := Handle(router, registry, metadata, handler); err != nil {
		t.Fatalf("失败路由无法重试: %v", err)
	}
	if _, err := registry.JSON(context.Background()); err != nil {
		t.Fatal(err)
	}
	metadata.Path, metadata.OperationID = "/three", "readThree"
	if err := Handle(router, registry, metadata, handler); !errors.Is(err, ErrRegistryFrozen) {
		t.Fatalf("冻结文档注册错误: %v", err)
	}
	if err := registry.ValidateRouter(router, "/"); err != nil {
		t.Fatalf("冻结失败留下了路由: %v", err)
	}
	other, _ := NewRegistry(openapi3.Info{Title: "接口", Version: "1"})
	if err := Handle(router, other, metadata, handler); !errors.Is(err, route.ErrRouterFrozen) || len(other.operations) != 0 {
		t.Fatalf("冻结路由留下了文档: %v", err)
	}
}

// TestHandleConcurrentRegistration 验证重复注册与不同注册使用一致的路由、文档锁顺序。
func TestHandleConcurrentRegistration(t *testing.T) {
	registry, _ := NewRegistry(openapi3.Info{Title: "接口", Version: "1"})
	router := route.NewRouter()
	var wait sync.WaitGroup
	const registrations = 12
	for range registrations {
		wait.Go(func() {
			err := Handle(router, registry, Operation{Method: http.MethodDelete, Path: "/users", OperationID: "delete"}, func() error { return nil })
			if err != nil && !errors.Is(err, route.ErrDuplicateRoute) {
				t.Errorf("并发注册错误: %v", err)
			}
		})
	}
	wait.Wait()
	if err := registry.ValidateRouter(router, "/"); err != nil {
		t.Fatal(err)
	}
	encoded, err := registry.JSON(context.Background())
	if err != nil || !strings.Contains(string(encoded), `"204"`) {
		t.Fatalf("空返回未推导无内容状态: %s %v", encoded, err)
	}
}

// TestHandleBatchRejectsConflictBeforePublication 校验同批内的契约冲突不会污染分组或注册表。
func TestHandleBatchRejectsConflictBeforePublication(t *testing.T) {
	reg, err := NewRegistry(openapi3.Info{Title: "批量接口", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	r := route.NewRouter()
	batch := []Endpoint{
		{Operation: Operation{Method: http.MethodGet, Path: "/products", OperationID: "products"}, Handler: func() string { return "list" }},
		{Operation: Operation{Method: http.MethodPost, Path: "/products", OperationID: "products"}, Handler: func() string { return "new" }},
	}
	if err = r.Group("/api", func(g *route.Group) error {
		if err := HandleBatch(g, reg, batch); !errors.Is(err, ErrDuplicateOperationID) {
			t.Fatalf("同批重复操作名返回 %v", err)
		}
		if len(reg.operations) != 0 || len(reg.operationIDs) != 0 || reg.document.Paths.Len() != 0 {
			t.Fatal("失败后残留操作")
		}
		batch[1].Operation.OperationID = "create"
		return HandleBatch(g, reg, batch)
	}); err != nil {
		t.Fatal(err)
	}
	if err = reg.ValidateRouter(r, "/api"); err != nil {
		t.Fatal(err)
	}
	item := reg.document.Paths.Value("/api/products")
	if item == nil || item.Get == nil || item.Post == nil || len(reg.operations) != 2 {
		t.Fatal("分组契约不完整")
	}
}
