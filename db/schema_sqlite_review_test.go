package db

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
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
	for _, name := range []string{"pragma_database_list", "pragma_table_list", "pragma_table_xinfo", "pragma_index_list"} {
		t.Run(name, func(t *testing.T) {
			database, raw := newModelScanSQLite(t)
			if _, err := raw.Exec("CREATE TABLE " + name + "(business_value TEXT); CREATE TEMP TABLE " + name + "(business_value TEXT); CREATE TABLE items(actual_value INTEGER PRIMARY KEY)"); err != nil {
				t.Fatal(err)
			}
			info := assertSQLiteResolvedColumns(t, database, raw, "items", true, []string{"actual_value"})
			if info.Columns[0].Nullable || !info.Columns[0].PrimaryKey {
				t.Fatalf("行号主键被同名业务表干扰：%+v", info)
			}
			assertSQLiteResolvedColumns(t, database, raw, name, true, []string{"business_value"})
		})
	}
}

// 读取在等待物理连接之前已经发出，随后安装的权威缓存不能被该旧请求重新覆盖。
func TestSQLiteSchemaPendingReadCannotReplaceInstalledCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		database, raw := newModelScanSQLite(t)
		if _, err := raw.Exec("CREATE TABLE items(old_value TEXT)"); err != nil {
			t.Fatal(err)
		}
		reserved, err := raw.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = reserved.Close() }()
		waiting := raw.Stats().WaitCount
		finished := make(chan error, 1)
		go func() {
			_, err := database.GetSchemaInfo(t.Context(), "items", true)
			finished <- err
		}()
		synctest.Wait()
		if raw.Stats().WaitCount <= waiting {
			t.Fatal("回归未让结构读取在物理连接池等待")
		}
		const identity = "sqlite-authoritative-install"
		content, err := json.Marshal(schemaCacheEnvelope{Version: schemaCacheVersion, Identity: identity, Dialect: "sqlite", Tables: []TableSchema{
			{Table: "main.items", Columns: []SchemaColumn{{Name: "installed_value"}}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		if err := database.LoadSchemaCache(content, identity); err != nil {
			t.Fatal(err)
		}
		if err := reserved.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
		info, err := database.GetSchemaInfo(t.Context(), "main.items", false)
		if err != nil || len(info.Columns) != 1 || info.Columns[0].Name != "installed_value" {
			t.Fatalf("旧读取覆盖了后安装的权威缓存：%+v，%v", info, err)
		}
	})
}

// 未列入目录的同名虚拟表只能在当前物理连接读取，不能借用或生成 main 持久缓存。
func TestSQLiteSchemaSyntheticRelationsRemainLocal(t *testing.T) {
	database, raw := newModelScanSQLite(t)
	const identity = "sqlite-synthetic-relations"
	cache := schemaCacheEnvelope{Version: schemaCacheVersion, Identity: identity, Dialect: "sqlite", Tables: []TableSchema{
		{Table: "main.pragma_table_info", Columns: []SchemaColumn{{Name: "wrong"}}},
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

// 重启后允许读取已保存的主库结构，但真实局部关系、强制刷新和导出不能借用该缓存。
func TestSQLiteSchemaOfflineCachePreservesScope(t *testing.T) {
	database, raw := newModelScanSQLite(t)
	const identity = "sqlite-offline-cache"
	content, err := json.Marshal(schemaCacheEnvelope{Version: schemaCacheVersion, Identity: identity, Dialect: "sqlite", Tables: []TableSchema{
		{Table: "main.absent", Columns: []SchemaColumn{{Name: "saved_value"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.LoadSchemaCache(content, identity); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"absent", "ABSENT", "main.absent"} {
		info, err := database.GetSchemaInfo(t.Context(), table, false)
		if err != nil || info.Table != table || len(info.Columns) != 1 || info.Columns[0].Name != "saved_value" {
			t.Errorf("未限定名称没有保留重启缓存契约：%s，%+v，%v", table, info, err)
		}
	}
	if _, err := raw.Exec("ATTACH DATABASE ':memory:' AS archive"); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"absent", "main.absent", "temp.absent", "archive.absent"} {
		if _, err := database.GetSchemaInfo(t.Context(), table, true); err == nil {
			t.Errorf("强制刷新 %s 隐藏了真实关系不存在的错误", table)
		}
		if _, err := database.ExportSchemaCache(t.Context(), identity, []string{table}); err == nil {
			t.Errorf("不存在的关系 %s 借用旧缓存重新导出", table)
		}
	}
	for _, table := range []string{"temp.absent", "archive.absent", "unknown.absent"} {
		if _, err := database.GetSchemaInfo(t.Context(), table, false); err == nil {
			t.Errorf("显式局部名称 %s 错误回退主库缓存", table)
		}
	}
	if _, err := raw.Exec("CREATE TABLE archive.absent(attached_value TEXT)"); err != nil {
		t.Fatal(err)
	}
	assertSQLiteResolvedColumns(t, database, raw, "absent", false, []string{"attached_value"})
	if _, err := raw.Exec("CREATE TEMP TABLE absent(temporary_value TEXT)"); err != nil {
		t.Fatal(err)
	}
	assertSQLiteResolvedColumns(t, database, raw, "absent", false, []string{"temporary_value"})
	info, err := database.GetSchemaInfo(t.Context(), "main.absent", false)
	if err != nil || len(info.Columns) != 1 || info.Columns[0].Name != "saved_value" {
		t.Fatalf("读取局部关系污染了已保存的主库结构：%+v，%v", info, err)
	}
}
