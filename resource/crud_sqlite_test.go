//go:build cgo

package resource_test

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"github.com/zhuhanxin0308/thinkgo/v3/db/connector"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
	"github.com/zhuhanxin0308/thinkgo/v3/testkit"
)

// TestResourceWrites 验证真实请求、数据库默认值、更新、事务回滚和输出投影。
func TestResourceWrites(t *testing.T) {
	connector.RegisterBuiltins()
	database, err := db.Connect(db.Config{Type: "sqlite", Database: filepath.Join(t.TempDir(), "items.sqlite"), MaxOpenConns: 1, MaxIdleConns: 1})
	if err != nil {
		t.Fatal(err)
	}
	host := testkit.New(t, testkit.Options{Database: database, Register: func(app *framework.App) error {
		if err := app.RegisterModel("Item", &item{}); err != nil {
			return err
		}
		return app.RegisterRouteLoader(func(app *framework.App) error {
			registry, err := openapi.NewRegistry(openapi3.Info{Title: "商品", Version: "1"})
			if err != nil {
				return err
			}
			return items.Register(app.Route(), registry, itemHandlers)
		})
	}})
	for _, sql := range []string{
		"CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE, payload BLOB DEFAULT X'CAFE')",
		"CREATE TRIGGER drop_insert AFTER INSERT ON items WHEN NEW.name = 'gone' BEGIN DELETE FROM items WHERE id = NEW.id; END",
		"CREATE TRIGGER drop_update AFTER UPDATE ON items WHEN NEW.name = 'gone' BEGIN DELETE FROM items WHERE id = NEW.id; END",
	} {
		if _, err := database.Execute(sql); err != nil {
			t.Fatal(err)
		}
	}
	request := func(method, path, name string, status int) string {
		t.Helper()
		var body any
		if name != "" {
			body = map[string]string{"name": name}
		}
		response, err := host.JSON(method, path, body)
		if err != nil || response.Code != status {
			t.Fatalf("%s %s 预期 %d，实际为 %#v，错误 %v", method, path, status, response, err)
		}
		return response.Body.String()
	}
	const collection, single = "/items", "/items/1"
	request(http.MethodPost, collection, "first", http.StatusCreated)
	request(http.MethodPost, collection, "first", http.StatusInternalServerError)
	request(http.MethodPost, collection, "gone", http.StatusInternalServerError)
	request(http.MethodPatch, single, "second", http.StatusOK)
	request(http.MethodPatch, single, "gone", http.StatusInternalServerError)
	for _, path := range []string{collection, single} {
		body := request(http.MethodGet, path, "", http.StatusOK)
		if !strings.Contains(body, `"name":"second"`) || strings.Contains(body, "payload") || strings.Contains(body, `"id"`) {
			t.Fatalf("写入回滚或读取字段有误: %s", body)
		}
	}
	rows, err := database.Query("SELECT hex(payload) AS payload FROM items")
	if err != nil || len(rows) != 1 || rows[0]["payload"] != "CAFE" {
		t.Fatalf("未提交的字段被修改: %#v %v", rows, err)
	}
	if body := request(http.MethodDelete, single, "", http.StatusNoContent); body != "" {
		t.Fatalf("删除响应不应包含正文: %s", body)
	}
	request(http.MethodGet, single, "", http.StatusNotFound)
	request(http.MethodPatch, single, "last", http.StatusNotFound)
	request(http.MethodDelete, single, "", http.StatusNotFound)
}

// TestReadWithGetter 验证获取器依赖未公开的列时仍可计算展示值，输出类型只包含公开列。
func TestReadWithGetter(t *testing.T) {
	database := openItems(t)
	record := new(item)
	if _, err := db.NewModelFor(t.Context(), database, record); err != nil {
		t.Fatal(err)
	}
	if err := record.Getter("name", func(value any, row map[string]any) any {
		if row["id"] == int64(1) {
			return "首件"
		}
		return value
	}); err != nil {
		t.Fatal(err)
	}
	output, err := items.Read(record, 1)
	if err != nil || output.Name != "首件" {
		t.Fatalf("获取器没有拿到完整行: %#v %v", output, err)
	}
	page, err := items.List(record, 1, 1)
	if err != nil || len(page.List) != 1 || page.List[0] != output {
		t.Fatalf("列表和详情的获取器结果不一致: %#v %v", page, err)
	}
}

func openItems(t testing.TB) *db.DB {
	t.Helper()
	connector.RegisterBuiltins()
	database, err := db.Connect(db.Config{Type: "sqlite", Database: ":memory:", MaxOpenConns: 1, MaxIdleConns: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.Execute("CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT NOT NULL, payload BLOB)"); err != nil {
		t.Fatal(err)
	}
	const blobBytes = 1 << 20
	if _, err := database.Execute("INSERT INTO items VALUES (1, 'item', zeroblob(?))", blobBytes); err != nil {
		t.Fatal(err)
	}
	return database
}

// BenchmarkResourceRead 用同一行、同一输出比较完整模型映射和资源投影。
func BenchmarkResourceRead(b *testing.B) {
	model := new(item)
	if _, err := db.NewModelFor(b.Context(), openItems(b), model); err != nil {
		b.Fatal(err)
	}
	b.Run("FullRecord", func(b *testing.B) {
		for b.Loop() {
			var record item
			if ok, err := model.Where("id", 1).Find(&record); err != nil || !ok || record.Name != "item" {
				b.Fatal("读取完整记录失败", err)
			}
		}
	})
	b.Run("Output", func(b *testing.B) {
		for b.Loop() {
			if output, err := items.Read(model, 1); err != nil || output.Name != "item" {
				b.Fatal("读取资源失败", err)
			}
		}
	})
}
