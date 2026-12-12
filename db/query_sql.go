package db

import (
	"fmt"
	"strings"
)

var safeClauseKeywords = map[string]bool{
	"and": true, "or": true, "between": true, "is": true, "not": true,
	"null": true, "like": true, "in": true, "true": true, "false": true,
	"current_timestamp": true, "current_date": true, "current_time": true,
}

// resolveTable 结合配置的前缀解析出最终的表名。
func (q *Query) resolveTable() string {
	if q.rawTableName {
		return q.table
	}
	if q.db == nil {
		return q.table
	}
	return q.db.prefix + q.table
}

// wildcardFields 判断字段列表是否表示当前表的实时列集。
func wildcardFields(fields string) bool {
	fields = strings.TrimSpace(fields)
	return fields == "" || fields == "*"
}

// selectProjection 让 JOIN 的通配投影只返回主表列，避免同名列覆盖。
func (q *Query) selectProjection() string {
	if wildcardFields(q.fields) {
		if len(q.joins) > 0 {
			return q.resolveTable() + ".*"
		}
		return "*"
	}
	return strings.TrimSpace(q.fields)
}

// resolveJoinTable 为 JOIN 表套用与主表一致的前缀规则，避免主表带前缀而 JOIN 表不带导致表名错配。
// rawTable 为 true（通过 JoinRaw 注册）时按完整表名处理，不再追加前缀。
func (q *Query) resolveJoinTable(join joinClause) string {
	if join.rawTable || q.db == nil || q.db.prefix == "" {
		return join.table
	}
	return q.db.prefix + join.table
}

// rebind 把统一的 ? 占位符 SQL 转换为底层连接对应方言的占位符风格。
// 用于事务执行器和批量写入等绕过 SQLConnection 的直连路径，保证占位符一致。
func (q *Query) rebind(sqlStr string) string {
	if b := q.builder(); b != nil {
		return b.Rebind(sqlStr)
	}
	return sqlStr
}

// builder 返回底层 SQL 连接的方言构建器；非 SQL 连接（如 Mock/内存）返回 nil。
func (q *Query) builder() Builder {
	if q == nil || q.db == nil {
		return nil
	}
	if q.txOwner != nil && q.txOwner.connection != nil {
		return q.txOwner.connection.Builder
	}
	q.db.mu.RLock()
	defer q.db.mu.RUnlock()
	if q.db.connection == nil {
		return nil
	}
	if sqlConn, ok := q.db.connection.connection.(*SQLConnection); ok {
		if sqlConn == nil {
			return nil
		}
		return sqlConn.Builder
	}
	return nil
}

func (q *Query) transactionConnection() (*SQLConnection, error) {
	if q == nil || q.txOwner == nil || q.txOwner.connection == nil {
		return nil, fmt.Errorf("%w: 查询未绑定有效事务连接", ErrInvalidTransaction)
	}
	if err := q.txOwner.active(); err != nil {
		return nil, err
	}
	return q.txOwner.connection, nil
}

// quoteSafeClause 引用已通过 Query 安全入口校验的字段 token；Raw 入口不会调用本函数。
func (q *Query) quoteSafeClause(clause string) string {
	builder := q.builder()
	if builder == nil || clause == "" {
		return clause
	}
	return quoteConditionIdentifiers(clause, builder.QuoteIdentifier)
}

func quoteConditionIdentifiers(clause string, quote func(string) string) string {
	locations := expressionWordPattern.FindAllStringIndex(clause, -1)
	if len(locations) == 0 {
		return clause
	}
	var result strings.Builder
	last := 0
	for _, location := range locations {
		result.WriteString(clause[last:location[0]])
		token := clause[location[0]:location[1]]
		lower := strings.ToLower(token)
		isFunction := false
		for index := location[1]; index < len(clause); index++ {
			if clause[index] == ' ' || clause[index] == '\t' || clause[index] == '\n' || clause[index] == '\r' {
				continue
			}
			isFunction = clause[index] == '('
			break
		}
		if safeClauseKeywords[lower] || isFunction && allowedExpressionFunctions[lower] || isAggregateDistinctModifier(clause, location[0], location[1]) {
			result.WriteString(token)
		} else {
			result.WriteString(quote(token))
		}
		last = location[1]
	}
	result.WriteString(clause[last:])
	return result.String()
}

func isAggregateDistinctModifier(clause string, start, end int) bool {
	if !strings.EqualFold(clause[start:end], "distinct") {
		return false
	}
	left := start - 1
	for left >= 0 && (clause[left] == ' ' || clause[left] == '\t' || clause[left] == '\n' || clause[left] == '\r') {
		left--
	}
	if left <= 0 || clause[left] != '(' {
		return false
	}
	fnEnd := left
	for fnEnd > 0 && (clause[fnEnd-1] == ' ' || clause[fnEnd-1] == '\t' || clause[fnEnd-1] == '\n' || clause[fnEnd-1] == '\r') {
		fnEnd--
	}
	fnStart := fnEnd
	for fnStart > 0 && ((clause[fnStart-1] >= 'A' && clause[fnStart-1] <= 'Z') || (clause[fnStart-1] >= 'a' && clause[fnStart-1] <= 'z') || clause[fnStart-1] == '_') {
		fnStart--
	}
	switch strings.ToLower(clause[fnStart:fnEnd]) {
	case "count", "sum", "avg", "min", "max":
	default:
		return false
	}
	right := end
	hasSpace := false
	for right < len(clause) && (clause[right] == ' ' || clause[right] == '\t' || clause[right] == '\n' || clause[right] == '\r') {
		hasSpace = true
		right++
	}
	if !hasSpace || right >= len(clause) {
		return false
	}
	next := clause[right]
	return (next >= 'A' && next <= 'Z') || (next >= 'a' && next <= 'z') || next == '_'
}

// ensureValid 检查查询构建器状态是否合法。
func (q *Query) ensureValid() error {
	if q == nil {
		return fmt.Errorf("%w: 查询器不能为空", ErrInvalidQuery)
	}
	if q.err != nil {
		return q.err
	}
	if q.table == "" {
		return fmt.Errorf("%w: 表名不能为空", ErrInvalidQuery)
	}
	if q.db == nil {
		return ErrDatabaseUnavailable
	}
	if q.txOwner != nil {
		if err := q.txOwner.active(); err != nil {
			return err
		}
	} else if err := q.db.WithConnection(func(Connection) error { return nil }); err != nil {
		return err
	}
	if err := q.validateQueryArgumentAppend(0); err != nil {
		return err
	}
	return nil
}

// logContext 返回查询构建器上下文，便于调试。
// 注意：where 片段为参数化 SQL（如 "id = ?"），不含值；绑定参数仅记录数量，
// 不记录具体值，避免敏感数据（密码/令牌/PII）通过错误日志泄露。
func (q *Query) logContext() map[string]interface{} {
	dialect := ""
	if currentBuilder := q.builder(); currentBuilder != nil {
		dialect = currentBuilder.DialectName()
	}
	clauses, _ := q.sqlParts()
	where := make([]string, 0, len(clauses))
	for _, condition := range clauses {
		where = append(where, redactSQLText(condition, dialect))
	}
	return map[string]interface{}{
		"table":     q.table,
		"where":     where,
		"arg_count": q.argumentCount(),
		"order":     q.order,
		"limit":     q.limit,
		"offset":    q.offset,
	}
}

// reportError 上报查询错误。
func (q *Query) reportError(operation string, err error, extra map[string]interface{}) error {
	if err == nil {
		return nil
	}
	logger := q.errorLogger()
	if logger == nil {
		return err
	}
	ctx := q.logContext()
	for key, value := range extra {
		ctx[key] = value
	}
	return reportDatabaseError(logger, operation, err, ctx)
}

// errorLogger 在构造查询形状前检查日志能力，缺少查询或数据库时保留错误返回。
func (q *Query) errorLogger() Logger {
	if q == nil || q.db == nil {
		return nil
	}
	return q.db.errorLogger()
}

// reportWriteError 仅在需要记录时整理写入字段名，始终避免把字段值传给日志器。
func (q *Query) reportWriteError(operation string, err error, data map[string]interface{}, expressions []setExpression) error {
	if err == nil {
		return nil
	}
	logger := q.errorLogger()
	if logger == nil {
		return err
	}
	ctx := q.logContext()
	ctx["fields"] = sortedDatabaseKeys(data)
	if expressions != nil {
		ctx["setExprs"] = expressions
	}
	return reportDatabaseError(logger, operation, err, ctx)
}

// traceOperation 为 ORM 终端操作记录脱敏后的查询形状和耗时。
func (q *Query) traceOperation(operation string) func() {
	if q == nil || q.db == nil || !q.db.queryLoggingEnabled() {
		return func() {}
	}
	return q.db.traceQueryOperation(operation, q.logContext())
}

// BuildSelectSQL 构造完整的 SELECT SQL 语句（不执行），通常用于子查询或调试。
// 返回参数沿用查询构造时的容器快照语义，修改它们不会改变后续查询。
// 对应 ThinkPHP 的 Db::name('user')->where('id', 1)->buildSql()
func (q *Query) BuildSelectSQL() (string, []interface{}, error) {
	if err := q.ensureValid(); err != nil {
		return "", nil, q.reportError("build_sql", err, nil)
	}

	tableName := q.resolveTable()
	fields := q.selectProjection()
	if q.aggregateExpression != nil {
		if err := q.aggregateExpression.validate(); err != nil {
			return "", nil, q.reportError("build_sql", err, nil)
		}
		fields = fmt.Sprintf("%s(%s) AS %s", strings.ToUpper(strings.TrimSpace(q.aggregateExpression.Function)), q.aggregateExpression.Field, q.aggregateExpression.Alias)
	}
	group := q.group
	builder := q.builder()
	lockSpec := LockSpec{}
	if builder != nil {
		tableName = builder.QuoteIdentifier(tableName)
		fields = builder.QuoteFields(fields)
		if group != "" {
			group = builder.QuoteFields(group)
		}
		var err error
		lockSpec, err = builder.Lock(q.lockMode)
		if err != nil {
			return "", nil, q.reportError("build_sql", err, nil)
		}
		if builder.DialectName() == "oracle" && q.lockMode != LockNone && (q.limit > 0 || q.offset > 0) {
			return "", nil, q.reportError("build_sql", fmt.Errorf("%w: Oracle 不支持分页与悲观锁组合", ErrUnsupportedFeature), nil)
		}
	} else {
		switch q.lockMode {
		case LockNone:
		case LockForUpdate:
			lockSpec.Tail = " FOR UPDATE"
		case LockForShare:
			lockSpec.Tail = " LOCK IN SHARE MODE"
		default:
			return "", nil, q.reportError("build_sql", ErrUnsupportedLockMode, nil)
		}
	}
	var sqlBuilder strings.Builder
	where, args := q.sqlParts()
	allArgs := make([]interface{}, 0, len(args)+len(q.havingArgs))

	sqlBuilder.WriteString("SELECT ")
	if q.distinct {
		sqlBuilder.WriteString("DISTINCT ")
	}
	sqlBuilder.WriteString(fields)

	sqlBuilder.WriteString(" FROM ")
	sqlBuilder.WriteString(tableName)
	sqlBuilder.WriteString(lockSpec.TableHint)

	for _, join := range q.joins {
		joinTable := q.resolveJoinTable(join)
		if builder != nil {
			joinTable = builder.QuoteIdentifier(joinTable)
		}
		sqlBuilder.WriteString(fmt.Sprintf(" %s %s ON %s", join.joinType, joinTable, join.condition))
	}

	if len(where) > 0 {
		sqlBuilder.WriteString(" WHERE ")
		sqlBuilder.WriteString(strings.Join(where, " AND "))
		allArgs = append(allArgs, args...)
	}

	if group != "" {
		sqlBuilder.WriteString(" GROUP BY ")
		sqlBuilder.WriteString(group)
	}

	if q.having != "" {
		sqlBuilder.WriteString(" HAVING ")
		sqlBuilder.WriteString(q.having)
		allArgs = append(allArgs, q.havingArgs...)
	}

	// 排序 + 分页：交由方言构建器生成，避免硬编码 MySQL 的 LIMIT/OFFSET
	// 在 SQL Server/Oracle 上产生非法 SQL。无方言构建器（Mock 连接）时回退 MySQL 风格。
	if builder != nil {
		orderClause, limitClause := builder.Pagination(q.order, q.limit, q.offset)
		sqlBuilder.WriteString(orderClause)
		sqlBuilder.WriteString(limitClause)
		sqlBuilder.WriteString(lockSpec.Tail)
	} else {
		if q.order != "" {
			sqlBuilder.WriteString(" ORDER BY ")
			sqlBuilder.WriteString(q.order)
		}
		if q.limit > 0 {
			sqlBuilder.WriteString(fmt.Sprintf(" LIMIT %d", q.limit))
		}
		if q.offset > 0 {
			sqlBuilder.WriteString(fmt.Sprintf(" OFFSET %d", q.offset))
		}
		sqlBuilder.WriteString(lockSpec.Tail)
	}

	if err := detachBoundValues(allArgs); err != nil {
		return "", nil, err
	}
	return sqlBuilder.String(), allArgs, nil
}

// needsRawSelect 判断查询是否必须走 RawQueryable 完整 SQL 通道
// （JOIN/GROUP/HAVING/DISTINCT/悲观锁均无法通过简单 Builder.Select 表达）。
func (q *Query) needsRawSelect() bool {
	return len(q.joins) > 0 || q.group != "" || q.having != "" || q.distinct || q.lockMode != LockNone
}

// clone 克隆一个全新的 Query 实例，用于保证链式调用状态完全隔离和安全。
func (q *Query) clone() *Query {
	if q == nil {
		return nil
	}
	cloned := *q
	if q.complexWhereArgs {
		where, args := q.sqlParts()
		if _, err := cloneDatabaseValues(args); err != nil {
			// 派生失败仍保留条件供诊断，后续错误日志只能统计成功保存的绑定。
			cloned.queryConditions = queryConditions{where: where, nodes: q.fullPredicate().nodes, nodeBuilder: q.nodeBuilder}
			cloned.complexWhereArgs = false
			cloned.setError(err)
		}
	}
	// 原生标量和字节等已隔离且满足节点预算；复杂值保留整组派生时的预算检查。
	if q.complexHavingArgs {
		var err error
		cloned.havingArgs, err = cloneDatabaseValues(q.havingArgs)
		if err != nil {
			cloned.complexHavingArgs = false
			cloned.setError(err)
		}
	}
	cloned.setExprs = append([]setExpression(nil), q.setExprs...)
	if q.aggregateExpression != nil {
		aggregate := *q.aggregateExpression
		cloned.aggregateExpression = &aggregate
	}
	return &cloned
}

func (q *Query) operationPredicate() (Predicate, error) {
	if q == nil {
		return newPredicate(), nil
	}
	predicate := q.fullPredicate().clone()
	return predicate, predicate.err
}

// appendQueryNode 以条件树为来源，同步生成 SQL 执行路径使用的派生缓存。
func (q *Query) appendQueryNode(connector string, node PredicateNode, builder Builder) *Query {
	return q.appendCondition(connector, node, builder, nil)
}

// 批量追加只让第一个通过校验的条件开块。被拒绝的条件不会分隔前后有效的 OR。
func (q *Query) appendCondition(connector string, node PredicateNode, builder Builder, batchCapacity *int) *Query {
	node, err := clonePredicateNode(node)
	if err != nil {
		return q.setError(err)
	}
	clause, args, err := predicateNodeSQL(node, builder)
	if err != nil {
		return q.setError(err)
	}
	if err := q.validateQueryArgumentAppend(len(args)); err != nil {
		return q.setError(err)
	}
	switch {
	case connector == "OR":
		q.detachLastBlock()
	case batchCapacity == nil:
		q.startBlock(0)
	case *batchCapacity > 0:
		q.startBlock(*batchCapacity)
		*batchCapacity = 0
	}
	q.args = append(q.args, args...)
	q.trackComplexArgs(args)
	q.nodeBuilder = builder
	q.nodes = appendPredicateNode(q.nodes, connector, node)
	if connector == "OR" && len(q.where) > 0 {
		last := len(q.where) - 1
		// 绑定已经追加，旧节点仍须按当前方言重新引用标识符并复核 Raw 条件。
		combined, err := redrawPredicateSQL(q.nodes[last], builder, q.where[last], clause)
		if err != nil {
			return q.setError(err)
		}
		q.where[last] = combined
	} else {
		q.where = append(q.where, clause)
	}
	return q
}
