package db

import (
	"fmt"
	"maps"
	"reflect"
)

// loadRelations 始终按原始主表键关联。已请求的关联继续覆盖同名展示字段。
func (mq *ModelQuery) loadRelations(rows, raw []map[string]any) error {
	if mq == nil || mq.model == nil || len(rows) == 0 || len(mq.relations) == 0 {
		return nil
	}
	plan, needsSnapshot, planErr := mq.relationLoadPlan()
	if len(plan) == 0 {
		return planErr
	}
	if len(rows) > 1 {
		// 自定义驱动可重复返回同一行。挂载前分开重复的根映射，关联值由 loadRelation 按父行隔离。
		seen := make(map[uintptr]bool, len(rows))
		for i, row := range rows {
			id := reflect.ValueOf(row).Pointer()
			if seen[id] {
				rows[i] = maps.Clone(row)
			} else {
				seen[id] = true
			}
		}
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
	// 有效前缀执行成功后，才报告后续名称错误，保留 With 声明顺序的首个失败。
	return planErr
}

func (mq *ModelQuery) relationLoadPlan() ([]RelationDefinition, bool, error) {
	mq.model.mu.RLock()
	defer mq.model.mu.RUnlock()
	plan := make([]RelationDefinition, 0, len(mq.relations))
	loaded := make(map[string]bool, len(mq.relations))
	needsSnapshot := false
	for _, name := range mq.relations {
		if loaded[name] {
			return plan, needsSnapshot, fmt.Errorf("%w: 关联 %q 重复预加载", ErrInvalidRelation, name)
		}
		relation, ok := mq.model.relations[name]
		if !ok {
			return plan, needsSnapshot, fmt.Errorf("%w: 关联 %q 未定义", ErrInvalidRelation, name)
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
