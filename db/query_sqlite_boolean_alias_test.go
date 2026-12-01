package db

import "testing"

// SQLite 中，已有标识符可以遮蔽 TRUE/FALSE 常量，原始 HAVING 必须保留相同的名字解析。
func TestGroupedCountSQLiteBooleanAliases(t *testing.T) {
	database, raw := newModelScanSQLite(t)
	if _, err := raw.Exec("CREATE TABLE orders (category INTEGER NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("INSERT INTO orders VALUES (0), (1), (2)"); err != nil {
		t.Fatal(err)
	}
	for _, alias := range []string{"true", "false"} {
		query := database.Table("orders").Field("category AS " + alias).Group("category").HavingRaw(alias)
		rows, err := query.Select()
		if err != nil || len(rows) != 2 {
			t.Fatalf("原分组选取应保留非零两组：%v, %v", rows, err)
		}
		total, err := query.Count()
		if err != nil || total != int64(len(rows)) {
			t.Errorf("原始过滤对别名 %q 的计数应为 %d，实际 %d, %v", alias, len(rows), total, err)
		}
	}
}

// SQLite 允许 LIKE 作为操作数名称，也允许未绑定的双引号名称回退为字符串。
// 计数派生表既不能丢弃原先可解析的别名，也不能引入改变原有过滤的新名称。
func TestGroupedCountSQLitePreservesContextualOperandNames(t *testing.T) {
	database, raw := newModelScanSQLite(t)
	if _, err := raw.Exec("CREATE TABLE orders (category INTEGER NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("INSERT INTO orders VALUES (0), (1), (2)"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, projection, having string
		want                     int
	}{
		{"操作数", "category AS like", "like", 2},
		{"操作符", "category AS like", "category LIKE '1'", 1},
		{"原有字面量", "category AS bucket", `"tg_one"`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := database.Table("orders").Field(tc.projection).Group("category").HavingRaw(tc.having)
			rows, err := query.Select()
			if err != nil || len(rows) != tc.want {
				t.Fatalf("原分组结果：%v, %v", rows, err)
			}
			count, err := query.Count()
			if err != nil || count != int64(len(rows)) {
				t.Fatalf("计数派生表改变原过滤结果：%d，原始 %d，错误 %v", count, len(rows), err)
			}
		})
	}
}
