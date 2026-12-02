package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// persistentSchemaTableKey 把 SQLite 的持久结构绑定到 main，拒绝导入连接局部的关系。
func persistentSchemaTableKey(dialect, table string) (string, error) {
	namespace, name, err := splitSchemaTable(table)
	if err != nil {
		return "", err
	}
	if dialect != "sqlite" {
		return table, nil
	}
	if namespace != "" && !strings.EqualFold(namespace, "main") {
		return "", fmt.Errorf("%w: SQLite 临时表及附加数据库不能用于跨连接结构缓存", ErrInvalidQuery)
	}
	return sqliteSchemaCacheKey(name), nil
}

// 输入已通过 ASCII 标识符校验，大小写折叠与 SQLite 的关系名称比较保持一致。
func sqliteSchemaCacheKey(name string) string {
	name = strings.ToLower(name)
	if name == "sqlite_schema" {
		name = "sqlite_master"
	}
	return "main." + name
}

func (connection *SQLConnection) getSQLiteSchemaInfo(ctx context.Context, table, namespace, name string, refresh, persistent bool) (result TableSchema, resultErr error) {
	main := strings.EqualFold(namespace, "main")
	if main && !refresh && !persistent {
		if cached, found := connection.cachedSchemaInfo(table, sqliteSchemaCacheKey(name)); found {
			return cached, nil
		}
	}
	if persistent && namespace != "" && !main {
		return TableSchema{}, fmt.Errorf("%w: SQLite 临时表及附加数据库不能导出结构缓存", ErrInvalidQuery)
	}
	physical, err := connection.DB.Conn(ctx)
	if err != nil {
		return TableSchema{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, physical.Close()) }()
	namespace, catalog, err := connection.resolveSQLiteSchema(ctx, physical, namespace, name)
	if err != nil {
		return TableSchema{}, err
	}
	cacheKey := ""
	if catalog && strings.EqualFold(namespace, "main") {
		cacheKey = sqliteSchemaCacheKey(name)
	} else if persistent {
		return TableSchema{}, fmt.Errorf("%w: SQLite 表 %q 未解析为 main 目录成员，不能导出结构缓存", ErrInvalidQuery, table)
	}
	return connection.readSchemaInfo(ctx, table, cacheKey, refresh, func() ([]map[string]interface{}, error) {
		query, args := sqliteSchemaCatalogQuery(namespace, name)
		rows, err := physical.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		return scanSQLRows(rows, connection.Builder, connection.Location())
	})
}

// 直接 PRAGMA 不会被同名业务表遮蔽；原生名称匹配也保留 sqlite_temp_master 等目录别名。
func (connection *SQLConnection) resolveSQLiteSchema(ctx context.Context, physical *sql.Conn, namespace, name string) (string, bool, error) {
	// SQLite 保留目录名不可被业务表占用，但 table_list 不统一识别其全部合法别名。
	switch strings.ToLower(name) {
	case "sqlite_schema", "sqlite_master":
		if namespace == "" {
			namespace = "main"
		}
		return namespace, true, nil
	case "sqlite_temp_schema", "sqlite_temp_master":
		if namespace == "" || strings.EqualFold(namespace, "temp") {
			return "temp", true, nil
		}
	}
	prefix := ""
	if namespace != "" {
		prefix = `"` + strings.ReplaceAll(namespace, `"`, `""`) + `".`
	}
	rows, err := physical.QueryContext(ctx, "PRAGMA "+prefix+"table_list('"+strings.ReplaceAll(name, "'", "''")+"')")
	if err != nil {
		return "", false, err
	}
	tables, err := scanSQLRows(rows, connection.Builder, connection.Location())
	if err != nil {
		return "", false, err
	}
	available := make(map[string]bool, len(tables))
	for _, table := range tables {
		available[schemaValueText(table["schema"])] = true
	}
	if len(available) == 0 {
		// 同名虚拟模块可能只在当前连接注册；允许读取，禁止借用 main 的共享缓存。
		if namespace == "" {
			namespace = "main"
		}
		return namespace, false, nil
	}
	for _, preferred := range []string{"temp", "main"} {
		if available[preferred] {
			return preferred, true, nil
		}
	}
	rows, err = physical.QueryContext(ctx, "PRAGMA database_list")
	if err != nil {
		return "", false, err
	}
	databases, err := scanSQLRows(rows, connection.Builder, connection.Location())
	if err != nil {
		return "", false, err
	}
	var selected string
	var selectedSequence int64
	for _, database := range databases {
		candidate := schemaValueText(database["name"])
		if !available[candidate] {
			continue
		}
		sequence, err := strconv.ParseInt(schemaValueText(database["seq"]), 10, 64)
		if err != nil {
			return "", false, fmt.Errorf("%w: SQLite 附加数据库序号无效", ErrInvalidDatabaseRow)
		}
		if selected == "" || sequence < selectedSequence {
			selected, selectedSequence = candidate, sequence
		}
	}
	if selected == "" {
		return "", false, fmt.Errorf("%w: SQLite 表目录与附加数据库列表不一致", ErrInvalidDatabaseRow)
	}
	return selected, true, nil
}
