package resource_test

import (
	"net/http"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/binding"
	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
	"github.com/zhuhanxin0308/thinkgo/v3/resource"
	"github.com/zhuhanxin0308/thinkgo/v3/route"
)

type item struct {
	*db.Model
	ID      int64
	Name    string
	Payload []byte
}

func (*item) ConfigureModel(m *db.Model) error {
	m.Table("items").AutoTimestamp(false)
	return nil
}

type itemOutput struct {
	Name string `json:"name" thinkgo:"name,readonly"`
}

type keyInput struct {
	binding.Input
	ID int64 `path:"id" json:"-" validate:"required"`
}

var items = resource.CRUD[*item, int64, itemOutput]{
	Name: "Item", Path: "/items", Key: "id", ReadFields: "name", WriteFields: "id,name",
}

type nameInput struct {
	binding.Input
	Name string `json:"name" validate:"required"`
}

type updateInput struct {
	binding.Input
	ID   int64  `path:"id" json:"-" validate:"required"`
	Name string `json:"name" validate:"required"`
}

var itemHandlers = resource.Handlers{
	List: func(model *item) (*db.Paginator[itemOutput], error) {
		return items.List(model, 1, db.DefaultPageSize)
	},
	Create: func(input nameInput, req *framework.Request, app *framework.App) (itemOutput, error) {
		data := struct {
			ID   int64
			Name string
		}{Name: input.Name}
		return items.Create(app, req, &data, &data.ID)
	},
	Read: func(input keyInput, model *item) (itemOutput, error) {
		return items.Read(model, input.ID)
	},
	Update: func(input updateInput, req *framework.Request, app *framework.App) (itemOutput, error) {
		return items.Update(app, req, input.ID, func(model *item) { model.Name = input.Name })
	},
	Delete: func(input keyInput, req *framework.Request, app *framework.App) error {
		return items.Delete(app, req, input.ID)
	},
}

// TestResourceRegistration 验证分组、动作标识、状态码和错误声明，不依赖数据库连接。
func TestResourceRegistration(t *testing.T) {
	registry, err := openapi.NewRegistry(openapi3.Info{Title: "商品", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	router := route.NewRouter()
	if err := router.Group("/api", func(group *route.Group) error {
		return items.Register(group, registry, itemHandlers)
	}); err != nil {
		t.Fatal(err)
	}
	if err := registry.ValidateRouter(router, "/api"); err != nil {
		t.Fatal(err)
	}
	encoded, err := registry.JSON(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	spec, err := openapi3.NewLoader().LoadFromData(encoded)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path, method, id string
		status           int
		detail           bool
	}{
		{"/api/items", http.MethodGet, "Item.list", http.StatusOK, false},
		{"/api/items", http.MethodPost, "Item.create", http.StatusCreated, false},
		{"/api/items/{id}", http.MethodGet, "Item.read", http.StatusOK, true},
		{"/api/items/{id}", http.MethodPatch, "Item.update", http.StatusOK, true},
		{"/api/items/{id}", http.MethodDelete, "Item.delete", http.StatusNoContent, true},
	} {
		op := spec.Paths.Value(tc.path).GetOperation(tc.method)
		if op == nil || op.OperationID != tc.id || op.Responses.Status(tc.status) == nil ||
			(op.Responses.Status(http.StatusNotFound) != nil) != tc.detail {
			t.Fatalf("资源契约不匹配: %s %s", tc.method, tc.path)
		}
	}
	if err := items.Register(route.NewRouter(), registry, itemHandlers); err == nil {
		t.Fatal("重复注册资源未报告错误")
	}
}
