package db

import (
	"fmt"
	"maps"
)

// loadRelations 始终按原始主表键关联。已请求的关联继续覆盖同名展示字段。
func (mq *ModelQuery) loadRelations(rows, raw []map[string]any) error {
	if mq == nil || mq.model == nil || len(rows) == 0 || len(mq.relations) == 0 {
		return nil
	}
	plan, needsSnapshot, err := mq.relationLoadPlan()
	if err != nil {
		return err
	}
	if raw == nil {
		raw = rows
		if needsSnapshot {
			// 仅同名挂载会替换后续关联的源键。浅拷贝即可隔离根字段赋值。
			raw = make([]map[string]any, len(rows))
			for i, row := range rows {
				raw[i] = maps.Clone(row)
			}
		}
	}
	for _, relation := range plan {
		if err := mq.loadRelation(rows, raw, relation); err != nil {
			return err
		}
	}
	return nil
}

func (mq *ModelQuery) relationLoadPlan() ([]RelationDefinition, bool, error) {
	mq.model.mu.RLock()
	defer mq.model.mu.RUnlock()
	plan := make([]RelationDefinition, 0, len(mq.relations))
	loaded := make(map[string]bool, len(mq.relations))
	needsSnapshot := false
	for _, name := range mq.relations {
		if loaded[name] {
			return nil, false, fmt.Errorf("%w: 关联 %q 重复预加载", ErrInvalidRelation, name)
		}
		relation, ok := mq.model.relations[name]
		if !ok {
			return nil, false, fmt.Errorf("%w: 关联 %q 未定义", ErrInvalidRelation, name)
		}
		key := relation.LocalKey
		if relation.Type == relationBelongsTo {
			key = relation.ForeignKey
		}
		needsSnapshot = needsSnapshot || loaded[key]
		loaded[name] = true
		plan = append(plan, relation)
	}
	return plan, needsSnapshot, nil
}
