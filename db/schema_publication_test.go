package db

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
)

// 旧读取已经观察到迁移前的结构，延迟交付时不能覆盖更新的成功刷新或整份导入。
func TestSchemaPublicationAfterConcurrentRefreshOrLoad(t *testing.T) {
	for _, mode := range []string{"刷新成功", "刷新失败", "安装包含此表", "安装移除此表"} {
		t.Run(mode, func(t *testing.T) {
			observed, resume := make(chan struct{}), make(chan struct{})
			schemaErr := errors.New("目录暂时不可用")
			var orderReads atomic.Int32
			database := newCursorProjectionTestDB(t, &builder.Pgsql{}, func(_ string, args []driver.NamedValue) ([]string, [][]driver.Value, error) {
				columns := []string{"name", "data_type"}
				if args[1].Value == "other" {
					return columns, [][]driver.Value{{"other_id", "integer"}}, nil
				}
				switch orderReads.Add(1) {
				case 1:
					close(observed)
					<-resume
					return columns, [][]driver.Value{{"before_ddl", "integer"}}, nil
				case 2:
					if mode == "刷新失败" {
						return nil, nil, schemaErr
					}
				}
				return columns, [][]driver.Value{{"after_ddl", "integer"}}, nil
			})
			type result struct {
				schema TableSchema
				err    error
			}
			older := make(chan result, 1)
			go func() {
				schema, err := database.GetSchemaInfo(t.Context(), "orders", false)
				older <- result{schema, err}
			}()
			<-observed
			// 另一张表的目录读取也能在旧结果返回之前完成。
			if _, err := database.GetSchemaInfo(t.Context(), "other", true); err != nil {
				close(resume)
				t.Fatal(err)
			}
			want, reads := "after_ddl", int32(2)
			var nextErr error
			switch mode {
			case "刷新成功", "刷新失败":
				_, nextErr = database.GetSchemaInfo(t.Context(), "orders", true)
				if mode == "刷新失败" {
					want = "before_ddl"
					if errors.Is(nextErr, schemaErr) {
						nextErr = nil
					} else {
						t.Errorf("缺少预期的目录读取错误：%v", nextErr)
					}
				}
			default:
				tables := []TableSchema{}
				if mode == "安装包含此表" {
					want, reads = "restored", 1
					tables = append(tables, TableSchema{Table: "orders", Columns: []SchemaColumn{{Name: want, DataType: "integer"}}})
				}
				content, err := json.Marshal(schemaCacheEnvelope{Version: schemaCacheVersion, Dialect: "postgres", Identity: "test", Tables: tables})
				if err != nil {
					close(resume)
					t.Fatal(err)
				}
				nextErr = database.LoadSchemaCache(content, "test")
			}
			close(resume)
			if nextErr != nil {
				t.Fatal(nextErr)
			}
			first := <-older
			if first.err != nil || len(first.schema.Columns) != 1 || first.schema.Columns[0].Name != "before_ddl" {
				t.Fatalf("旧请求应返回它读取的数据：%+v", first)
			}
			cached, err := database.GetSchemaInfo(t.Context(), "orders", false)
			if err != nil || len(cached.Columns) != 1 || cached.Columns[0].Name != want || orderReads.Load() != reads {
				t.Fatalf("最终缓存或数据库读取次数错误：%+v，%v，%d", cached, err, orderReads.Load())
			}
		})
	}
}
