package db

import (
	"context"
	"errors"
	"fmt"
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
	return "main." + name, nil
}

func (connection *SQLConnection) getSQLiteSchemaInfo(ctx context.Context, table, namespace, name string, refresh, persistent bool) (result TableSchema, resultErr error) {
	if strings.EqualFold(namespace, "main") {
		return connection.readSchemaInfo(ctx, table, "main."+name, refresh, func() ([]map[string]interface{}, error) {
			query, args := sqliteSchemaCatalogQuery("main", name)
			return connection.QueryContext(ctx, query, args...)
		})
	}
	if persistent && namespace != "" {
		return TableSchema{}, fmt.Errorf("%w: SQLite 临时表及附加数据库不能导出结构缓存", ErrInvalidQuery)
	}
	physical, err := connection.DB.Conn(ctx)
	if err != nil {
		return TableSchema{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, physical.Close()) }()
	if namespace == "" {
		// 按 SQLite 的 temp、main、附加顺序查找。未登记的同名虚拟表仍由 main 的 PRAGMA 解析。
		const resolve = `SELECT COALESCE((
    SELECT tables."schema" FROM pragma_table_list(?) AS tables
    JOIN pragma_database_list AS databases ON databases.name = tables."schema"
    WHERE tables.name = ? COLLATE NOCASE
    ORDER BY tables."schema" = 'temp' DESC, databases.seq
    LIMIT 1), 'main')`
		if err := physical.QueryRowContext(ctx, resolve, name, name).Scan(&namespace); err != nil {
			return TableSchema{}, err
		}
	}
	cacheKey := ""
	if strings.EqualFold(namespace, "main") {
		cacheKey = "main." + name
	} else if persistent {
		return TableSchema{}, fmt.Errorf("%w: SQLite 表 %q 解析为连接局部关系，不能导出结构缓存", ErrInvalidQuery, table)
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
