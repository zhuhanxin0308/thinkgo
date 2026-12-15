// Package resource 提供类型化资源接口共用的路由、查询和事务流程。
package resource

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"github.com/zhuhanxin0308/thinkgo/v3/exception"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
)

// Model 由匿名嵌入 *db.Model 的业务模型指针实现。方法被同名字段遮蔽时编译失败。
type Model interface {
	Field(string) *db.ModelQuery
	HasGetters() bool
	Create(any) error
	Save(...any) error
	Delete(...any) error
}

// CRUD 只保存资源定义。ReadFields 为公开列，WriteFields 为更新时读取的主键和可写列。
// 每次操作独立解析模型，不在资源定义中持有请求或事务。
type CRUD[M Model, K comparable, O any] struct {
	Name, Path                   string
	Key, ReadFields, WriteFields string
}

// Handlers 保留每个动作的原始函数，以便按真实签名绑定并读取源码注释。
type Handlers struct {
	List, Create, Read, Update, Delete any
}

// Register 把五个动作挂到调用方传入的路由分组，沿用分组前缀和中间件。
func (c CRUD[M, K, O]) Register(router openapi.RouteRegistrar, registry *openapi.Registry, handlers Handlers) error {
	if c.Name == "" || c.Path == "" || c.Key == "" || c.ReadFields == "" || c.WriteFields == "" {
		return fmt.Errorf("%w: 资源缺少名称、路径、主键或字段声明", openapi.ErrInvalidOperation)
	}
	detail := c.Path + "/:id"
	actions := []struct {
		method, path, action string
		status               int
		handler              any
	}{
		{http.MethodGet, c.Path, "list", http.StatusOK, handlers.List},
		{http.MethodPost, c.Path, "create", http.StatusCreated, handlers.Create},
		{http.MethodGet, detail, "read", http.StatusOK, handlers.Read},
		{http.MethodPatch, detail, "update", http.StatusOK, handlers.Update},
		{http.MethodDelete, detail, "delete", http.StatusNoContent, handlers.Delete},
	}
	endpoints := make([]openapi.Endpoint, len(actions))
	for i, op := range actions {
		metadata := openapi.Operation{
			Method: op.method, Path: op.path, OperationID: c.Name + "." + op.action,
			SuccessStatus: op.status, Tags: []string{c.Name},
		}
		if op.path == detail {
			metadata.ErrorStatuses = []int{http.StatusNotFound}
		}
		endpoints[i] = openapi.Endpoint{Operation: metadata, Handler: op.handler}
	}
	return openapi.HandleBatch(router, registry, endpoints)
}

// projected 让列表和详情使用相同的获取器输入。获取器能依赖整行，
// 未注册获取器时才裁剪查询列，接口输出始终受 DTO 限制。
func projected(model Model, fields string) *db.ModelQuery {
	const allColumns = "*"
	if model.HasGetters() {
		fields = allColumns
	}
	return model.Field(fields)
}

// List 按主键稳定排序，直接映射输出结构体。
func (c CRUD[M, K, O]) List(model M, page, size int) (*db.Paginator[O], error) {
	return db.Paginate[O](projected(model, c.ReadFields).Order(c.Key), page, size)
}

// Read 直接映射到输出结构体，不为只读请求建立可保存记录的快照。
func (c CRUD[M, K, O]) Read(model M, key K) (O, error) {
	var output O
	err := c.find(model, key, c.ReadFields, &output)
	return output, missingResource(err)
}

func (c CRUD[M, K, O]) find(model M, key K, fields string, target any) error {
	found, err := projected(model, fields).Where(c.Key, key).Find(target)
	if err == nil && !found {
		return db.ErrModelRecordMissing
	}
	return err
}

func missingResource(err error) error {
	if errors.Is(err, db.ErrModelRecordMissing) {
		return exception.NewHttpException(http.StatusNotFound, "资源不存在").WithCause(err)
	}
	return err
}

// Create 在插入后读取写回的主键。重新查询可获得数据库默认值及触发器的结果。
func (c CRUD[M, K, O]) Create(app *framework.App, req *framework.Request, data any, key *K) (O, error) {
	return c.write(app, req, key, func(model M) error {
		return model.Create(data)
	})
}

// Update 仅加载可编辑列和主键，字段赋值由强类型业务代码完成。
func (c CRUD[M, K, O]) Update(app *framework.App, req *framework.Request, key K, apply func(M)) (O, error) {
	return c.write(app, req, &key, func(model M) error {
		if apply == nil {
			return db.ErrInvalidModel
		}
		if err := c.find(model, key, c.WriteFields, model); err != nil {
			return missingResource(err)
		}
		apply(model)
		return missingResource(model.Save())
	})
}

// Delete 保留 ORM 的软删除及模型事件，不为删除读取无关的大字段。
func (c CRUD[M, K, O]) Delete(app *framework.App, req *framework.Request, key K) error {
	return transaction(app, req, func(model M) error {
		if err := c.find(model, key, c.Key, model); err != nil {
			return missingResource(err)
		}
		return missingResource(model.Delete())
	})
}

// write 将写入和结果读取放在同一事务内，回读失败属于写入失败，不能误报为客户端找不到资源。
func (c CRUD[M, K, O]) write(app *framework.App, req *framework.Request, key *K, work func(M) error) (O, error) {
	var output O
	if key == nil {
		return output, db.ErrInvalidModel
	}
	err := transaction(app, req, func(model M) error {
		if err := work(model); err != nil {
			return err
		}
		return c.find(model, *key, c.ReadFields, &output)
	})
	if err != nil {
		var zero O
		return zero, err
	}
	return output, nil
}

func transaction[M Model](app *framework.App, req *framework.Request, work func(M) error) error {
	if req == nil {
		return db.ErrInvalidDatabaseContext
	}
	database, err := framework.ResolveServiceAs[*db.DB](app, framework.ServiceDB)
	if err != nil {
		return err
	}
	return database.TransactionContext(req.Context(), func(tx *db.Tx) error {
		model, err := framework.ResolveModel[M](req, db.WithModelTransaction(tx))
		if err != nil {
			return err
		}
		return work(model)
	})
}
