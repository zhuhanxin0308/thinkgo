package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"testing"
)

// 名称解析必须与同一连接上的普通查询一致，字段、主键和 DDL 不能来自不同模式。
func TestSQLiteSchemaResolvesConnectionNamespaces(t *testing.T) {
	database, raw := newModelScanSQLite(t)
	_, err := raw.Exec(`ATTACH ':memory:' AS z_first;
		ATTACH ':memory:' AS a_second;
		CREATE TABLE z_first.archived(id INTEGER PRIMARY KEY AUTOINCREMENT, archived_at TEXT);
		CREATE TABLE a_second.archived(id TEXT PRIMARY KEY, later_value TEXT);
		CREATE TABLE main.orders(id INTEGER PRIMARY KEY AUTOINCREMENT, current_state TEXT);
		CREATE TABLE z_first.orders(id TEXT PRIMARY KEY, archived_state TEXT);
		CREATE TEMP TABLE orders(id TEXT PRIMARY KEY, staged_amount INTEGER);
		CREATE TEMP VIEW current_orders AS SELECT id, staged_amount FROM temp.orders`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		table          string
		columns        []string
		auto, nullable bool
	}{
		{"archived", []string{"id", "archived_at"}, true, false},
		{"ArChIvEd", []string{"id", "archived_at"}, true, false},
		{"a_second.archived", []string{"id", "later_value"}, false, true},
		{"orders", []string{"id", "staged_amount"}, false, true},
		{"temp.orders", []string{"id", "staged_amount"}, false, true},
		{"main.orders", []string{"id", "current_state"}, true, false},
		{"z_first.orders", []string{"id", "archived_state"}, false, true},
		{"current_orders", []string{"id", "staged_amount"}, false, true},
	} {
		t.Run(tc.table, func(t *testing.T) {
			for _, refresh := range []bool{true, false} {
				info := assertSQLiteResolvedColumns(t, database, raw, tc.table, refresh, tc.columns)
				if info.Columns[0].AutoIncrement != tc.auto || info.Columns[0].Nullable != tc.nullable {
					t.Fatalf("主键元数据来自其他关系：%+v", info)
				}
			}
		})
	}
	if _, err := database.GetSchemaInfo(t.Context(), "missing", true); err == nil {
		t.Fatal("真正不存在的表不应生成结构")
	}
	if _, err := raw.Exec("DETACH z_first"); err != nil {
		t.Fatal(err)
	}
	assertSQLiteResolvedColumns(t, database, raw, "archived", false, []string{"id", "later_value"})
}

// main 的缓存不能遮住之后出现的临时表，局部关系变更后也不能读取其他时刻的缓存。
func TestSQLiteSchemaLocalRelationsDoNotPolluteCache(t *testing.T) {
	database, raw := newModelScanSQLite(t)
	for _, step := range []struct {
		ddl   string
		field string
	}{
		{"CREATE TABLE items(main_value TEXT)", "main_value"},
		{"CREATE TEMP TABLE items(local_value INTEGER)", "local_value"},
		{"DROP TABLE temp.items; CREATE TEMP TABLE items(replaced_value BLOB)", "replaced_value"},
		{"DROP TABLE temp.items", "main_value"},
	} {
		if _, err := raw.Exec(step.ddl); err != nil {
			t.Fatal(err)
		}
		assertSQLiteResolvedColumns(t, database, raw, "items", false, []string{step.field})
	}
}

// 两个物理连接各有自己的临时表；解析与读取必须占用同一连接，且不能共享局部结构。
func TestSQLiteSchemaKeepsPhysicalConnection(t *testing.T) {
	database, raw := newModelScanSQLite(t)
	raw.SetMaxOpenConns(2)
	raw.SetMaxIdleConns(2)
	first, err := raw.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = first.Close() })
	second, err := raw.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = second.Close() })
	for _, tc := range []struct {
		connection *sql.Conn
		field      string
	}{{first, "left_value"}, {second, "right_value"}} {
		if _, err := tc.connection.ExecContext(t.Context(), "CREATE TEMP TABLE local_items("+tc.field+" TEXT NOT NULL)"); err != nil {
			t.Fatal(err)
		}
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	assertSQLiteResolvedColumns(t, database, raw, "local_items", false, []string{"left_value"})
	reserved, err := raw.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reserved.Close() }()
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	assertSQLiteResolvedColumns(t, database, raw, "local_items", false, []string{"right_value"})
}

// 可跨进程的缓存只承载 main；局部关系不能以未限定名称绕过导出或导入检查。
func TestSQLiteSchemaRejectsLocalPersistentCache(t *testing.T) {
	database, raw := newModelScanSQLite(t)
	_, err := raw.Exec(`CREATE TABLE items(main_value TEXT);
		CREATE TEMP TABLE items(local_value TEXT);
		ATTACH ':memory:' AS archive;
		CREATE TABLE archive.old_items(archived_value TEXT)`)
	if err != nil {
		t.Fatal(err)
	}
	const identity = "sqlite-local-identity"
	for _, tables := range [][]string{{"items"}, {"temp.items"}, {"archive.old_items"}, {"old_items"}, {"main.items", "items"}} {
		if content, err := database.ExportSchemaCache(t.Context(), identity, tables); !errors.Is(err, ErrInvalidQuery) || content != nil {
			t.Errorf("局部关系 %v 被导出：%s，%v", tables, content, err)
		}
	}
	content, err := database.ExportSchemaCache(t.Context(), identity, []string{"main.items"})
	if err != nil {
		t.Fatal(err)
	}
	if err := database.LoadSchemaCache(content, identity); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"temp.items", "archive.old_items", "sqlite_temp_schema", "sqlite_temp_master", "main.SQLITE_TEMP_MASTER"} {
		cache := schemaCacheEnvelope{Version: schemaCacheVersion, Identity: identity, Dialect: "sqlite", Tables: []TableSchema{{Table: table, Columns: []SchemaColumn{{Name: "wrong"}}}}}
		invalid, err := json.Marshal(cache)
		if err != nil {
			t.Fatal(err)
		}
		if err := database.LoadSchemaCache(invalid, identity); !errors.Is(err, ErrInvalidQuery) {
			t.Errorf("局部关系 %s 被安装为跨连接缓存：%v", table, err)
		}
		assertSQLiteResolvedColumns(t, database, raw, "main.items", false, []string{"main_value"})
	}
	assertSQLiteResolvedColumns(t, database, raw, "items", false, []string{"local_value"})
}

func assertSQLiteResolvedColumns(t *testing.T, database *DB, raw *sql.DB, table string, refresh bool, want []string) TableSchema {
	t.Helper()
	info, err := database.GetSchemaInfo(t.Context(), table, refresh)
	if err != nil {
		t.Fatalf("读取 %s 的结构失败：%v", table, err)
	}
	var names []string
	for _, column := range info.Columns {
		names = append(names, column.Name)
	}
	rows, err := raw.Query("SELECT * FROM " + table + " LIMIT 0")
	if err != nil {
		t.Fatal(err)
	}
	actual, err := rows.Columns()
	if closeErr := rows.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil || info.Table != table || !slices.Equal(names, want) || !slices.Equal(names, actual) {
		t.Fatalf("%s 元数据与查询不符：结构=%v，查询=%v，期望=%v，错误=%v", table, names, actual, want, err)
	}
	return info
}
