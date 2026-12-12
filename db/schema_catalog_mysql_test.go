package db

import (
	"slices"
	"strings"
	"testing"
)

// 用两个同名表的目录关系执行实际关联；DATABASE() 是这里唯一需替换的 MySQL 函数。
func TestMySQLCatalogMatchesOnlyOwnPrimaryIndex(t *testing.T) {
	_, raw := newModelScanSQLite(t)
	for _, statement := range []string{
		"ATTACH DATABASE ':memory:' AS information_schema",
		"CREATE TABLE information_schema.COLUMNS (TABLE_SCHEMA, TABLE_NAME, COLUMN_NAME, COLUMN_TYPE, IS_NULLABLE, COLUMN_DEFAULT, COLUMN_KEY, EXTRA, ORDINAL_POSITION)",
		"CREATE TABLE information_schema.STATISTICS (TABLE_SCHEMA, TABLE_NAME, INDEX_NAME, COLUMN_NAME)",
		"INSERT INTO information_schema.COLUMNS VALUES ('a','orders','code','int','NO',NULL,'PRI','',1),('b','orders','code','int','NO',NULL,'PRI','',1)",
		"INSERT INTO information_schema.STATISTICS VALUES ('a','orders','unique_code','code'),('b','orders','PRIMARY','code'),('a','unrelated','PRIMARY','code')",
	} {
		if _, err := raw.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		table   string
		args    []any
		primary bool
	}{{"orders", []any{"", "orders"}, false}, {"a.orders", []any{"a", "orders"}, false}, {"b.orders", []any{"b", "orders"}, true}} {
		statement, args, err := schemaCatalogQuery("mysql", tc.table)
		if err != nil || !slices.Equal(args, tc.args) {
			t.Fatalf("%s: %v, %v", tc.table, args, err)
		}
		var name, typ, nullable, extra string
		var defaultValue any
		var primary bool
		err = raw.QueryRow(strings.ReplaceAll(statement, "DATABASE()", "'a'"), args...).Scan(&name, &typ, &nullable, &defaultValue, &primary, &extra)
		if err != nil || name != "code" || primary != tc.primary {
			t.Fatalf("%s: primary=%t err=%v", tc.table, primary, err)
		}
	}
}
