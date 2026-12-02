package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// readSQLiteSchemaRows 在同一事务快照读取列、主键索引和建表声明，避免元数据跨迁移拼接。
// 直接 PRAGMA 不会被同名业务表遮蔽；生成列仍可见，虚拟表隐藏参数列不进入结果。
// nil 表示原始目录确实没有字段；存在但全部隐藏的字段返回非 nil 空切片。
func (connection *SQLConnection) readSQLiteSchemaRows(ctx context.Context, transaction *sql.Tx, namespace, name string) ([]map[string]interface{}, error) {
	columns, err := connection.querySQLiteSchemaRows(ctx, transaction, sqliteSchemaPragma(namespace, "table_xinfo", name))
	if err != nil {
		return nil, err
	}
	if len(columns) == 0 {
		return nil, nil
	}
	var ddl sql.NullString
	var rootPage int64
	query := `SELECT sql, rootpage FROM "` + strings.ReplaceAll(namespace, `"`, `""`) + `".sqlite_schema WHERE type = 'table' AND name = ? COLLATE NOCASE`
	if err := transaction.QueryRowContext(ctx, query, name).Scan(&ddl, &rootPage); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	result := make([]map[string]interface{}, 0, len(columns))
	var rowIDColumn map[string]interface{}
	for _, raw := range columns {
		if schemaValueText(raw["hidden"]) == "1" {
			continue
		}
		column := map[string]interface{}{
			"name": raw["name"], "data_type": raw["type"], "not_null": raw["notnull"],
			"default_value": raw["dflt_value"], "primary_key": raw["pk"],
		}
		result = append(result, column)
		if schemaValueText(raw["pk"]) == "1" && strings.EqualFold(schemaValueText(raw["type"]), "INTEGER") {
			rowIDColumn = column
		}
	}
	if rowIDColumn != nil && rootPage > 0 {
		indexes, err := connection.querySQLiteSchemaRows(ctx, transaction, sqliteSchemaPragma(namespace, "index_list", name))
		if err != nil {
			return nil, err
		}
		hasPrimaryIndex := false
		for _, index := range indexes {
			if schemaValueText(index["origin"]) == "pk" {
				hasPrimaryIndex = true
				break
			}
		}
		// 普通行号别名没有独立 pk 索引；列级 DESC 和复合主键均有该索引。
		if !hasPrimaryIndex {
			rowIDColumn["not_null"] = true
		}
	}
	if len(result) > 0 {
		result[0]["create_sql"] = ddl.String
	}
	return result, nil
}

func (connection *SQLConnection) querySQLiteSchemaRows(ctx context.Context, transaction *sql.Tx, query string) ([]map[string]interface{}, error) {
	rows, err := transaction.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return scanSQLRows(rows, connection.Builder, connection.Location())
}

// pragma 来自内部固定名称；SQLite 不接受 PRAGMA 绑定参数，受检名称仍按 SQL 字面量引用。
func sqliteSchemaPragma(namespace, pragma, name string) string {
	prefix := ""
	if namespace != "" {
		prefix = `"` + strings.ReplaceAll(namespace, `"`, `""`) + `".`
	}
	return "PRAGMA " + prefix + pragma + "('" + strings.ReplaceAll(name, "'", "''") + "')"
}

// applySQLiteAutoIncrement 结合 SQLite 已验证的 DDL 与 PRAGMA 主键信息确定目标列。
// AUTOINCREMENT 是 SQLite 的保留语法，只能用于唯一 INTEGER PRIMARY KEY，且不属于可回退的标识符。
// 因此词法识别同时覆盖列级和表级主键，不能把普通 INTEGER PRIMARY KEY 当成显式自增。
func applySQLiteAutoIncrement(schema *TableSchema, ddl string) error {
	explicit, err := sqliteSchemaHasAutoIncrement(ddl)
	if err != nil || !explicit {
		return err
	}
	primaryIndex := -1
	for index, column := range schema.Columns {
		if !column.PrimaryKey {
			continue
		}
		if primaryIndex >= 0 || !strings.EqualFold(column.DataType, "INTEGER") {
			return fmt.Errorf("%w: SQLite 自增声明与主键元数据不一致", ErrInvalidDatabaseRow)
		}
		primaryIndex = index
	}
	if primaryIndex < 0 {
		return fmt.Errorf("%w: SQLite 自增声明缺少主键元数据", ErrInvalidDatabaseRow)
	}
	schema.Columns[primaryIndex].AutoIncrement = true
	return nil
}

// sqliteSchemaHasAutoIncrement 只处理数据库目录中的普通 CREATE TABLE 声明，不解释虚拟表参数。
func sqliteSchemaHasAutoIncrement(ddl string) (bool, error) {
	lexer := sqliteSchemaLexer{text: ddl}
	for _, keyword := range []string{"CREATE", "TABLE"} {
		token, word, err := lexer.next()
		if err != nil {
			return false, err
		}
		if !word || !strings.EqualFold(token, keyword) {
			return false, nil
		}
	}
	found := false
	for {
		token, word, err := lexer.next()
		if err != nil {
			return false, err
		}
		if token == "" {
			return found, nil
		}
		if word && strings.EqualFold(token, "AUTOINCREMENT") {
			found = true
		}
	}
}

// sqliteSchemaLexer 流式扫描目录 SQL，保留标识符边界，不分配完整 token 列表。
type sqliteSchemaLexer struct {
	text  string
	index int
}

func (lexer *sqliteSchemaLexer) next() (string, bool, error) {
	for lexer.index < len(lexer.text) {
		start := lexer.index
		current := lexer.text[start]
		if strings.ContainsRune(" \t\n\r\f\v", rune(current)) {
			lexer.index++
			continue
		}
		if current == '-' && start+1 < len(lexer.text) && lexer.text[start+1] == '-' {
			// SQLite 行注释只在 LF 结束，CR 本身仍属于注释内容。
			lexer.index += len("--")
			for lexer.index < len(lexer.text) && lexer.text[lexer.index] != '\n' {
				lexer.index++
			}
			continue
		}
		if current == '/' && start+1 < len(lexer.text) && lexer.text[start+1] == '*' {
			// SQLite 块注释不嵌套，允许延伸到输入末尾。
			lexer.index, _ = skipSQLBlockComment(lexer.text, start, "sqlite")
			continue
		}
		if current == '\'' || current == '"' || current == '`' || current == '[' {
			return lexer.quoted()
		}
		lexer.index++
		if sqliteSchemaWordByte(current) {
			for lexer.index < len(lexer.text) && sqliteSchemaWordByte(lexer.text[lexer.index]) {
				lexer.index++
			}
			return lexer.text[start:lexer.index], true, nil
		}
		return lexer.text[start:lexer.index], false, nil
	}
	return "", false, nil
}

func (lexer *sqliteSchemaLexer) quoted() (string, bool, error) {
	start := lexer.index
	closing := lexer.text[start]
	bracket := closing == '['
	if bracket {
		closing = ']'
	}
	lexer.index++
	for lexer.index < len(lexer.text) {
		current := lexer.text[lexer.index]
		lexer.index++
		if current != closing {
			continue
		}
		// 单/双引号与反引号通过重复闭合符转义；方括号在第一个 ] 结束，反斜杠无转义含义。
		if !bracket && lexer.index < len(lexer.text) && lexer.text[lexer.index] == closing {
			lexer.index++
			continue
		}
		return lexer.text[start:lexer.index], false, nil
	}
	return "", false, fmt.Errorf("%w: SQLite 建表声明包含未闭合引用", ErrInvalidDatabaseRow)
}

func sqliteSchemaWordByte(value byte) bool {
	return value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' ||
		value >= '0' && value <= '9' || value == '_' || value == '$' || value >= utf8.RuneSelf
}
