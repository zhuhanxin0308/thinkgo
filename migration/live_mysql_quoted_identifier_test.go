//go:build integration

package migration

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/db"
)

func TestLiveMySQLBacktickMigrationBoundaries(t *testing.T) {
	for _, mode := range []string{"", "NO_BACKSLASH_ESCAPES"} {
		t.Run("模式_"+mode, func(t *testing.T) {
			database, store := newLiveMySQLMigrationStore(t)
			ctx := t.Context()
			if err := database.WithConnection(func(c db.Connection) error {
				c.(*db.SQLConnection).DB.SetMaxOpenConns(1)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if mode != "" {
				if _, err := database.Execute("SET SESSION sql_mode = CONCAT(@@sql_mode, ',NO_BACKSLASH_ESCAPES')"); err != nil {
					t.Fatal(err)
				}
			}
			table := fmt.Sprintf("tg_quoted_names_%d", time.Now().UnixNano())
			const column = "`note``text\\`"
			const alias = "`seen\\`"
			if _, err := database.Execute("CREATE TABLE " + table + " (id BIGINT PRIMARY KEY, " + column + " INT) ENGINE=InnoDB"); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := database.Execute("DROP TABLE " + table); err != nil {
					t.Error(err)
				}
			})
			if _, err := database.Execute("INSERT INTO " + table + " VALUES (1, 1)"); err != nil {
				t.Fatal(err)
			}
			declared, err := NewTransactional("202612010001_quoted_select", firstChecksum, func(ctx context.Context, e Executor) error {
				rows, err := e.QueryContext(ctx, "SELECT "+column+" AS "+alias+" FROM "+table+" WHERE id = ?", 1)
				if err != nil {
					return err
				}
				if len(rows) != 1 || rows[0]["seen\\"] == nil {
					return fmt.Errorf("投影别名未保持原名: %v", rows)
				}
				return nil
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			current, err := NewSQL("202612010002_quoted_update", []string{
				"UPDATE " + table + " SET " + column + " = 2 WHERE id = 1",
				"INSERT INTO " + table + " VALUES (1, 3)",
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			registry := NewRegistry()
			for _, migration := range []Migration{declared, current} {
				if err := registry.Register(migration); err != nil {
					t.Fatal(err)
				}
			}
			runner, err := NewRunner(registry, store)
			if err != nil {
				t.Fatal(err)
			}
			result, err := runner.Apply(ctx)
			if err == nil || !strings.Contains(err.Error(), "1062") || len(result.Names) != 1 || result.Names[0] != declared.Name() {
				t.Fatalf("声明查询应成功，自动事务的第二条语句应触发主键冲突: %v %v", result, err)
			}
			rows, err := database.Query("SELECT " + column + " FROM " + table)
			if err != nil || len(rows) != 1 || fmt.Sprint(rows[0]["note`text\\"]) != "1" {
				t.Fatalf("主键冲突后第一项更新仍然可见: %v %v", rows, err)
			}
			history, err := store.Applied(ctx)
			if err != nil || len(history) != 1 || history[0].Name != declared.Name() {
				t.Fatalf("历史未与实际提交保持一致: %v %v", history, err)
			}
		})
	}
}
