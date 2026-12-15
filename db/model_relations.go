package db

import "fmt"

// sourceKey 是挂载关联前必须从父行保留的数据库键。
func (relation RelationDefinition) sourceKey() string {
	if relation.Type == relationBelongsTo {
		return relation.ForeignKey
	}
	return relation.LocalKey
}

// With 预加载指定关联。
func (m *Model) With(relations ...string) *ModelQuery {
	mq := m.newModelQuery()
	mq.relations = append([]string(nil), relations...)
	return mq
}

// DefineHasOne 定义一对一关联。
func (m *Model) DefineHasOne(name string, relatedModel *Model, foreignKey string, localKey string) error {
	return m.registerRelation(RelationDefinition{
		Name:       name,
		Type:       relationHasOne,
		Related:    relatedModel,
		ForeignKey: foreignKey,
		LocalKey:   localKey,
	})
}

// DefineHasMany 定义一对多关联。
func (m *Model) DefineHasMany(name string, relatedModel *Model, foreignKey string, localKey string) error {
	return m.registerRelation(RelationDefinition{
		Name:       name,
		Type:       relationHasMany,
		Related:    relatedModel,
		ForeignKey: foreignKey,
		LocalKey:   localKey,
	})
}

// DefineBelongsTo 定义反向关联。
func (m *Model) DefineBelongsTo(name string, relatedModel *Model, foreignKey string, ownerKey string) error {
	return m.registerRelation(RelationDefinition{
		Name:       name,
		Type:       relationBelongsTo,
		Related:    relatedModel,
		ForeignKey: foreignKey,
		OwnerKey:   ownerKey,
	})
}

// DefineBelongsToMany 定义多对多关联。
// pivotTable: 中间表名（不含前缀，框架会自动拼接）
// foreignKey: 当前模型在中间表中的外键字段名
// relatedForeignKey: 关联模型在中间表中的外键字段名
// localKey: 当前模型的主键字段名
// 对应 ThinkPHP 的 $this->belongsToMany(Role::class, 'user_role', 'role_id', 'user_id')
func (m *Model) DefineBelongsToMany(name string, relatedModel *Model, pivotTable string, foreignKey string, relatedForeignKey string, localKey string) error {
	return m.registerRelation(RelationDefinition{
		Name:              name,
		Type:              relationBelongsToMany,
		Related:           relatedModel,
		ForeignKey:        foreignKey,
		LocalKey:          localKey,
		PivotTable:        pivotTable,
		RelatedForeignKey: relatedForeignKey,
	})
}

func (m *Model) registerRelation(definition RelationDefinition) error {
	if m == nil || definition.Related == nil {
		return fmt.Errorf("%w: 当前模型和关联模型不能为空", ErrInvalidRelation)
	}
	if err := m.validationError(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRelation, err)
	}
	if err := definition.Related.validationError(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRelation, err)
	}
	identifiers := []string{definition.Name, definition.ForeignKey}
	switch definition.Type {
	case relationHasOne, relationHasMany:
		identifiers = append(identifiers, definition.LocalKey)
	case relationBelongsTo:
		identifiers = append(identifiers, definition.OwnerKey)
	case relationBelongsToMany:
		identifiers = append(identifiers, definition.LocalKey, definition.PivotTable, definition.RelatedForeignKey)
	default:
		return fmt.Errorf("%w: 未知关联类型 %q", ErrInvalidRelation, definition.Type)
	}
	for _, identifier := range identifiers {
		if err := validateIdentifier(identifier); err != nil {
			return fmt.Errorf("%w: 非法关联标识符 %q: %w", ErrInvalidRelation, identifier, err)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, duplicated := m.relations[definition.Name]; duplicated {
		return fmt.Errorf("%w: 关联 %q 已定义", ErrInvalidRelation, definition.Name)
	}
	m.relations[definition.Name] = definition
	return nil
}

// BelongsToMany 立即查询多对多关联。
// 先查中间表取关联 ID，再按连接的参数预算读取关联记录。
func (m *Model) BelongsToMany(relatedModel *Model, pivotTable string, foreignKey string, relatedForeignKey string, localKeyValue interface{}) ([]map[string]interface{}, error) {
	if err := validateImmediateRelation(m, relatedModel, pivotTable, foreignKey, relatedForeignKey); err != nil {
		return nil, err
	}
	mq := m.newModelQuery()
	relatedQuery := mq.relationModelQuery(relatedModel)
	if err := relatedQuery.validationError(); err != nil {
		return nil, err
	}
	keyValue, usable, err := resolveRelationKeyValue(localKeyValue)
	if err != nil {
		return nil, err
	}
	if !usable {
		return []map[string]interface{}{}, nil
	}
	// 1. 查询中间表，获取关联模型的 ID 列表
	pivotRows, err := mq.newRelationTableQuery(mq.query.db, pivotTable).Field(relatedForeignKey).Where(foreignKey+" = ?", keyValue).Select()
	if err != nil {
		return nil, fmt.Errorf("查询中间表 %s 失败: %w", pivotTable, err)
	}
	if len(pivotRows) == 0 {
		return []map[string]interface{}{}, nil
	}

	// 2. 提取关联模型 ID
	relatedKeys, err := collectRelationKeys(pivotRows, relatedForeignKey, mq.isOracleDialect())
	if err != nil {
		return nil, err
	}
	if len(relatedKeys) == 0 {
		return []map[string]interface{}{}, nil
	}

	// 3. 查询关联模型
	rows, err := selectRelationBatches(relatedQuery.prepareQuery(), relatedModel.primaryKeyField(), relatedKeys, true)
	if err != nil {
		return nil, err
	}
	oracleDialect := relatedQuery.isOracleDialect()
	for _, row := range rows {
		relatedModel.applyGetters(row, oracleDialect)
	}
	return rows, nil
}
