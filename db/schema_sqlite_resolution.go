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
	if strings.EqualFold(name, "sqlite_temp_schema") || strings.EqualFold(name, "sqlite_temp_master") {
		return "", fmt.Errorf("%w: SQLite 临时目录别名不能用于跨连接结构缓存", ErrInvalidQuery)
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
	// 领票必须早于等待连接和建立快照，后安装的缓存不能被旧请求覆盖。
	version := connection.reserveSchemaRead()
	physical, err := connection.DB.Conn(ctx)
	if err != nil {
		return TableSchema{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, physical.Close()) }()
	transaction, err := physical.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return TableSchema{}, err
	}
	defer func() {
		if err := transaction.Rollback(); !errors.Is(err, sql.ErrTxDone) {
			resultErr = errors.Join(resultErr, err)
		}
	}()
	resolved, catalog, err := connection.resolveSQLiteSchema(ctx, transaction, namespace, name)
	if err != nil {
		return TableSchema{}, err
	}
	cacheKey := ""
	if catalog && strings.EqualFold(resolved, "main") {
		cacheKey = sqliteSchemaCacheKey(name)
	} else if persistent {
		return TableSchema{}, fmt.Errorf("%w: SQLite 表 %q 未解析为 main 目录成员，不能导出结构缓存", ErrInvalidQuery, table)
	}
	read := func() ([]map[string]interface{}, error) {
		rows, err := connection.readSQLiteSchemaRows(ctx, transaction, resolved, name)
		if err != nil {
			return nil, err
		}
		// 快照正常结束后才能发布缓存，事务失败不能留下看似成功的新结构。
		return rows, transaction.Commit()
	}
	if namespace == "" && !refresh && !catalog {
		rows, err := read()
		if err != nil {
			return TableSchema{}, err
		}
		if err := ctx.Err(); err != nil {
			return TableSchema{}, err
		}
		// 先排除连接局部虚拟关系，再保留重启后的离线缓存读取契约；此路径不发布结构。
		if rows == nil {
			if cached, found := connection.cachedSchemaInfo(table, sqliteSchemaCacheKey(name)); found {
				return cached, nil
			}
		}
		return connection.readSchemaInfo(ctx, table, "", refresh, version, func() ([]map[string]interface{}, error) {
			return rows, nil
		})
	}
	return connection.readSchemaInfo(ctx, table, cacheKey, refresh, version, read)
}

// 直接 PRAGMA 不会被同名业务表遮蔽；原生名称匹配也保留 sqlite_temp_master 等目录别名。
func (connection *SQLConnection) resolveSQLiteSchema(ctx context.Context, transaction *sql.Tx, namespace, name string) (string, bool, error) {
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
	tables, err := connection.querySQLiteSchemaRows(ctx, transaction, sqliteSchemaPragma(namespace, "table_list", name))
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
	databases, err := connection.querySQLiteSchemaRows(ctx, transaction, "PRAGMA database_list")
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
