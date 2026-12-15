package db

import "strings"

func (q *Query) isOracleDialect() bool {
	if q == nil {
		return false
	}
	if b := q.builder(); b != nil {
		return strings.EqualFold(b.DialectName(), "oracle")
	}
	if q.db != nil {
		return strings.EqualFold(q.db.DialectName(), "oracle")
	}
	return false
}

func (mq *ModelQuery) isOracleDialect() bool {
	if mq == nil {
		return false
	}
	if mq.query != nil {
		// SetDB 不会改变已创建查询绑定的连接。
		return mq.query.isOracleDialect()
	}
	return mq.model.isOracleDialect()
}

func (m *Model) isOracleDialect() bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	database := m.db
	m.mu.RUnlock()
	return strings.EqualFold(database.DialectName(), "oracle")
}

// oracleRelationFields 只为 With 预加载的 Oracle 子表启用大写回退，其他只读对象仍按原键读取。
func (mq *ModelQuery) oracleRelationFields() map[string]bool {
	var fields map[string]bool
	for _, name := range mq.relations {
		mq.model.mu.RLock()
		related := mq.model.relations[name].Related
		mq.model.mu.RUnlock()
		if related.isOracleDialect() {
			if fields == nil {
				fields = make(map[string]bool)
			}
			fields[name] = true
		}
	}
	return fields
}

// lookupModelColumn 返回实际结果键，获取器可据此原位写回。仅 Oracle 在精确键缺失时尝试大写键。
func lookupModelColumn(row map[string]any, column string, oracleDialect bool) (string, any, bool) {
	value, exists := row[column]
	if !exists && oracleDialect {
		column = strings.ToUpper(column)
		value, exists = row[column]
	}
	return column, value, exists
}

// normalizeOracleModelRecordRow 为 Oracle 连接上嵌入 *Model 的活动记录补齐由大写列返回的逻辑列键，
// 非 Oracle 方言直接返回原始行，避免大小写敏感别名绕过缺失主键守卫。
func normalizeOracleModelRecordRow(mq *ModelQuery, metadata modelMetadata, raw map[string]any, oracleDialect bool) map[string]any {
	if raw == nil || !oracleDialect {
		return raw
	}
	var normalized map[string]any
	copyIfUppercase := func(column string) {
		if column == "" {
			return
		}
		if _, exists := raw[column]; exists {
			return
		}
		upper := strings.ToUpper(column)
		if upper == column {
			return
		}
		value, exists := raw[upper]
		if !exists {
			return
		}
		if normalized == nil {
			normalized = make(map[string]any, len(raw)+4)
			for key, existing := range raw {
				normalized[key] = existing
			}
		}
		normalized[column] = value
	}
	for _, field := range metadata.fields {
		copyIfUppercase(field.column)
	}
	if mq.model != nil {
		copyIfUppercase(mq.model.primaryKeyField())
		if mq.model.softDelete {
			copyIfUppercase(mq.model.deleteTimeField)
		}
	}
	if mq.query != nil {
		copyIfUppercase(mq.query.insertPrimaryKey)
	}
	if normalized != nil {
		return normalized
	}
	return raw
}
