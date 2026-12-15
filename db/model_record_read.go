package db

import (
	"fmt"
	"slices"
	"time"
)

// Refresh 按原始主键重新加载记录，丢弃未保存的修改并重新建立字段快照。
// 回滚后可通过原非事务模型调用；仍绑定已结束事务的句柄必须重新解析模型。
func (m *Model) Refresh() error {
	if err := m.operationReady(); err != nil {
		return err
	}
	if m.record == nil {
		return fmt.Errorf("%w: 未绑定记录", ErrInvalidModel)
	}
	r := m.record
	if !r.mu.TryLock() {
		return ErrModelRecordBusy
	}
	defer r.mu.Unlock()
	if err := r.validateOwner(); err != nil {
		return err
	}
	if r.tx != nil && r.tx != m.transaction {
		r.tx.mu.Lock()
		pending := r.tx.state == transactionActive || r.tx.state == transactionCompleting
		r.tx.mu.Unlock()
		if pending {
			return ErrModelRecordTransaction
		}
	}
	if !r.persisted || isZeroDBValue(r.identity) {
		return ErrModelIdentityMissing
	}
	if m.table != r.table || m.db != r.database || m.primaryKeyField() != r.primaryKey {
		return ErrModelIdentityChanged
	}
	found, err := m.WithTrashed().Where(r.primaryKey+" = ?", r.identity).Find(r.owner.Addr().Interface())
	if err != nil {
		return err
	}
	if !found {
		return ErrModelRecordMissing
	}
	return nil
}

// FindMap 查询动态字段；常规业务模型使用 Find 映射到结构体。
func (m *Model) FindMap() (map[string]any, error) { return m.newModelQuery().FindMap() }

// SelectMaps 查询动态字段列表；常规业务模型使用 Select 映射到结构体切片。
func (m *Model) SelectMaps() ([]map[string]any, error) { return m.newModelQuery().SelectMaps() }

// findRecordRow 仅在绑定记录或校验自定义驱动值时复制原始行。
func (mq *ModelQuery) findRecordRow(bindRecord bool) (map[string]any, map[string]any, error) {
	row, err := mq.prepareQuery().Find()
	if err != nil || row == nil {
		return nil, nil, err
	}
	transformed := len(mq.relations) > 0 || mq.model.HasGetters()
	raw := row
	if (bindRecord && transformed) || !reusableModelRow(row) {
		raw, err = cloneDatabaseMap(row)
		if err != nil {
			return nil, nil, err
		}
	} else if !transformed {
		return row, row, nil
	}
	if len(mq.relations) > 0 {
		if err := mq.loadRelations([]map[string]any{row}); err != nil {
			return nil, nil, err
		}
	}
	return mq.model.applyGetters(row, mq.isOracleDialect()), raw, nil
}

func (mq *ModelQuery) selectRecordRows(bindRecord bool) ([]map[string]any, []map[string]any, error) {
	rows, err := mq.prepareQuery().Select()
	if err != nil {
		return nil, nil, err
	}
	return mq.prepareRecordRows(rows, bindRecord)
}

// prepareRecordRows 在关联和获取器执行前隔离可保存记录的原值，并完成整批驱动值的校验。
func (mq *ModelQuery) prepareRecordRows(rows []map[string]any, bindRecord bool) ([]map[string]any, []map[string]any, error) {
	transformed := len(mq.relations) > 0 || mq.model.HasGetters()
	var raw []map[string]any
	var err error
	if bindRecord && transformed {
		// 获取器和关联可能修改每一行，活动记录需要保存所有原始行。
		raw, err = snapshotTransformedModelRows(rows)
	} else {
		raw, err = snapshotCustomModelRows(rows)
	}
	if err != nil {
		return nil, nil, err
	}
	if !transformed {
		return rows, raw, nil
	}
	if len(mq.relations) > 0 {
		rows = separateRelationParents(rows)
		if err := mq.loadRelations(rows); err != nil {
			return nil, nil, err
		}
	}
	oracleDialect := mq.isOracleDialect()
	for _, row := range rows {
		mq.model.applyGetters(row, oracleDialect)
	}
	return rows, raw, nil
}

// snapshotTransformedModelRows keeps every original column: a getter may
// change model configuration before binding, including which column is the
// primary key. Native driver values do not need a reflective graph traversal.
func snapshotTransformedModelRows(rows []map[string]any) ([]map[string]any, error) {
	if rows == nil {
		return nil, nil
	}
	raw := make([]map[string]any, len(rows))
	for i, row := range rows {
		if row == nil {
			continue
		}
		if reusableModelRow(row) {
			raw[i] = cloneNativeModelRow(row)
			continue
		}
		var err error
		raw[i], err = cloneDatabaseMap(row)
		if err != nil {
			return nil, err
		}
	}
	return raw, nil
}

// cloneNativeModelRow is only called for bounded, reusableModelRow values.
// The sole mutable type is []byte. As in cloneDatabaseMap, equal byte views
// share a copy, while different lengths are stored independently with cap=len.
func cloneNativeModelRow(row map[string]any) map[string]any {
	type byteView struct {
		first *byte
		len   int
	}
	out := make(map[string]any, len(row))
	var copies map[byteView][]byte
	for key, value := range row {
		if data, ok := value.([]byte); ok && data != nil {
			if len(data) == 0 {
				out[key] = []byte{}
				continue
			}
			view := byteView{first: &data[0], len: len(data)}
			cloned, seen := copies[view]
			if !seen {
				cloned = make([]byte, len(data))
				copy(cloned, data)
				if copies == nil {
					copies = make(map[byteView][]byte)
				}
				copies[view] = cloned
			}
			out[key] = cloned
			continue
		}
		out[key] = value
	}
	return out
}

// snapshotCustomModelRows 保留原生行；仅在遇到需校验的自定义行时复制行索引及相应的原值。
func snapshotCustomModelRows(rows []map[string]any) ([]map[string]any, error) {
	var raw []map[string]any
	for i, row := range rows {
		if reusableModelRow(row) {
			continue
		}
		snapshot, err := cloneDatabaseMap(row)
		if err != nil {
			return nil, err
		}
		if raw == nil {
			raw = slices.Clone(rows)
		}
		raw[i] = snapshot
	}
	if raw == nil {
		return rows, nil
	}
	return raw, nil
}

// reusableModelRow 仅复用驱动的标准标量。扫描到目标和绑定记录身份时仍会隔离字节切片。
func reusableModelRow(row map[string]any) bool {
	// 映射自身占一个节点，每个非空字段再计映射键、外层接口和实际值。
	const nodesPerColumn = 3
	if len(row) > (maxDatabaseValueNodes-1)/nodesPerColumn {
		return false
	}
	for _, value := range row {
		switch value.(type) {
		case nil, int64, float64, bool, string, []byte, time.Time:
		default:
			return false
		}
	}
	return true
}
