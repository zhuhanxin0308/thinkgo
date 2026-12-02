package db

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
)

// 同一 SQLite 表的 ASCII 大小写拼写共享刷新结果与持久身份。
func TestSQLiteSchemaCaseAliasesShareCache(t *testing.T) {
	database, raw := newModelScanSQLite(t)
	if _, err := raw.Exec("CREATE TABLE Items(first_value TEXT)"); err != nil {
		t.Fatal(err)
	}
	assertSQLiteResolvedColumns(t, database, raw, "main.ITEMS", false, []string{"first_value"})
	if _, err := raw.Exec("ALTER TABLE Items ADD COLUMN second_value TEXT"); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"items", "MAIN.ITEMS", "main.Items"} {
		assertSQLiteResolvedColumns(t, database, raw, table, table == "items", []string{"first_value", "second_value"})
	}
	const identity = "sqlite-case-aliases"
	content, err := database.ExportSchemaCache(t.Context(), identity, []string{"main.Items", "ITEMS"})
	if err != nil {
		t.Fatal(err)
	}
	var cache schemaCacheEnvelope
	if err := json.Unmarshal(content, &cache); err != nil {
		t.Fatal(err)
	}
	if len(cache.Tables) != 1 || cache.Tables[0].Table != "main.Items" {
		t.Fatalf("同一关系未按持久身份去重或丢失请求名：%+v", cache.Tables)
	}
	cache.Tables = append(cache.Tables, TableSchema{Table: "ITEMS", Columns: []SchemaColumn{{Name: "wrong"}}})
	invalid, err := json.Marshal(cache)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.LoadSchemaCache(invalid, identity); err == nil {
		t.Fatal("同一 SQLite 表的不同大小写被作为两张表安装")
	}
	assertSQLiteResolvedColumns(t, database, raw, "MAIN.items", false, []string{"first_value", "second_value"})
}

// 合法业务表不能遮蔽框架用于解析真实关系的 PRAGMA。
func TestSQLiteSchemaResolverIgnoresPragmaNamedTables(t *testing.T) {
	for _, name := range []string{"pragma_database_list", "pragma_table_list"} {
		t.Run(name, func(t *testing.T) {
			database, raw := newModelScanSQLite(t)
			if _, err := raw.Exec("CREATE TABLE " + name + "(business_value TEXT); CREATE TABLE items(actual_value TEXT)"); err != nil {
				t.Fatal(err)
			}
			assertSQLiteResolvedColumns(t, database, raw, "items", true, []string{"actual_value"})
			assertSQLiteResolvedColumns(t, database, raw, name, true, []string{"business_value"})
		})
	}
}

// 未列入目录的同名虚拟表只能在当前物理连接读取，不能借用或生成 main 持久缓存。
func TestSQLiteSchemaSyntheticRelationsRemainLocal(t *testing.T) {
	database, raw := newModelScanSQLite(t)
	const identity = "sqlite-synthetic-relations"
	cache := schemaCacheEnvelope{Version: schemaCacheVersion, Identity: identity, Dialect: "sqlite", Tables: []TableSchema{
		{Table: "main.pragma_table_info", Columns: []SchemaColumn{{Name: "wrong"}}},
		{Table: "main.absent", Columns: []SchemaColumn{{Name: "stale"}}},
	}}
	content, err := json.Marshal(cache)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.LoadSchemaCache(content, identity); err != nil {
		t.Fatal(err)
	}
	info, err := database.GetSchemaInfo(t.Context(), "pragma_table_info", false)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, column := range info.Columns {
		names = append(names, column.Name)
	}
	if !slices.Equal(names, []string{"cid", "name", "type", "notnull", "dflt_value", "pk"}) {
		t.Fatalf("虚拟关系错误地消费了持久缓存：%+v", info)
	}
	if _, err := database.GetSchemaInfo(t.Context(), "absent", false); err == nil {
		t.Fatal("真实关系不存在时仍从旧 main 缓存伪造结构")
	}
	for _, table := range []string{"pragma_table_info", "main.pragma_table_info"} {
		if content, err := database.ExportSchemaCache(t.Context(), identity, []string{table}); !errors.Is(err, ErrInvalidQuery) || content != nil {
			t.Errorf("连接局部虚拟关系 %s 被持久化：%s，%v", table, content, err)
		}
	}
	if _, err := raw.Exec("CREATE TEMP TABLE local_items(local_value TEXT)"); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"sqlite_temp_master", "sqlite_temp_schema"} {
		assertSQLiteResolvedColumns(t, database, raw, table, false, []string{"type", "name", "tbl_name", "rootpage", "sql"})
		if content, err := database.ExportSchemaCache(t.Context(), identity, []string{table}); !errors.Is(err, ErrInvalidQuery) || content != nil {
			t.Errorf("临时目录别名 %s 被持久化：%s，%v", table, content, err)
		}
	}
}
