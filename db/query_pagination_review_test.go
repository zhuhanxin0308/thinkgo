package db

import (
	"database/sql/driver"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
)

// 独立结果集的大小写不同字段在框架 map 中可并存，但大小写不敏感的派生表要求列名唯一。
func TestGroupedCountDoesNotIntroduceDuplicateDerivedColumns(t *testing.T) {
	for _, dialect := range []Builder{&builder.Sqlsrv{}, &builder.Mysql{}} {
		var statement string
		database := newCursorProjectionTestDB(t, dialect, func(query string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
			statement = query
			if strings.HasPrefix(query, "SELECT COUNT(*) AS tg_count FROM (") {
				return []string{"tg_count"}, [][]driver.Value{{int64(1)}}, nil
			}
			return []string{"bucket", "BUCKET"}, [][]driver.Value{{"a", "a"}}, nil
		})
		query := database.Table("orders").Field("category AS bucket, category AS BUCKET").
			Group("category").HavingField("COUNT(*)", ">", 0)
		rows, err := query.Select()
		if err != nil || len(rows) != 1 || rows[0]["bucket"] != "a" || rows[0]["BUCKET"] != "a" {
			t.Fatalf("普通分组投影不应发生冲突：%v / %v", rows, err)
		}
		if _, err = query.Count(); err != nil {
			t.Fatal(err)
		}
		first := dialect.QuoteFields("category AS bucket")
		second := dialect.QuoteFields("category AS BUCKET")
		if strings.Contains(statement, first) && strings.Contains(statement, second) {
			t.Fatalf("计数派生表包含两个同名列：%s", statement)
		}
		if dialect.DialectName() == "mysql" {
			// 双引号可随会话模式表示标识符或字符串，两种情况下派生表都必须只有一个同名输出。
			if _, err := query.HavingRaw(`"bucket" = ?`, "a").Count(); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(statement, first) || strings.Contains(statement, second) {
				t.Fatalf("双引号名称应保留首次匹配的输出：%s", statement)
			}
		}
	}
}
