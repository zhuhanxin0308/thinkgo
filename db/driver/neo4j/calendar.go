package neo4j

import (
	"fmt"
	"github.com/zhuhanxin0308/thinkgo/v3/db/internal/contract"
	"time"
)

// SDK 用进程时区重建 LocalDateTime。即使当前没有夏令时，历史上的跳时也可能吞掉一小时。
func needsCalendarTransport(zone *time.Location) bool {
	start, end := time.Unix(0, 0).In(zone).ZoneBounds()
	return !start.IsZero() || !end.IsZero()
}

// Neo4j 节点属性不能存储映射，因此用映射标记以 UTC 无损承载的日历字段，不会混淆真实时刻。
// 只处理选中的属性，保持一次查询，排序仍引用原始节点 n。
const calendarColumn = "thinkgo.calendar"
const calendarReturn = " AS p RETURN [k IN keys(p) | [k, CASE " +
	"WHEN p[k] IS :: LOCAL DATETIME NOT NULL THEN {civil:datetime({datetime:p[k], timezone:'UTC'})} " +
	"WHEN p[k] IS :: LIST<LOCAL DATETIME NOT NULL> NOT NULL THEN {civil:[d IN p[k] | datetime({datetime:d, timezone:'UTC'})]} " +
	"ELSE p[k] END]] AS `" + calendarColumn + "`"

func decodeCalendarRow(raw any, location *time.Location) (map[string]any, error) {
	fields, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("%w: 日历查询结果不是属性列表", ErrInvalidDatabaseRow)
	}
	row := make(map[string]any, len(fields))
	for _, field := range fields {
		pair, ok := field.([]any)
		if !ok || len(pair) != 2 {
			return nil, fmt.Errorf("%w: 日历查询属性格式错误", ErrInvalidDatabaseRow)
		}
		key, ok := pair[0].(string)
		if _, dup := row[key]; !ok || dup {
			return nil, fmt.Errorf("%w: 日历查询字段名无效或重复", ErrInvalidDatabaseRow)
		}
		var value any
		var err error
		if wrapped, ok := pair[1].(map[string]any); ok {
			value, err = decodeCivil(wrapped["civil"], location)
		} else {
			value, err = normalizeNeo4jValueInLocation(pair[1], location)
		}
		if err != nil {
			return nil, err
		}
		row[key] = value
	}
	return row, nil
}

func decodeCivil(raw any, location *time.Location) (any, error) {
	convert := func(item any) (time.Time, error) {
		civil, ok := item.(time.Time)
		if !ok {
			return time.Time{}, fmt.Errorf("%w: 无效的日历承载值 %T", ErrInvalidDatabaseRow, item)
		}
		return contract.WallClockTime(civil.UTC(), location)
	}
	list, ok := raw.([]any)
	if !ok {
		return convert(raw)
	}
	result := make([]any, len(list))
	for i, item := range list {
		value, err := convert(item)
		if err != nil {
			return nil, err
		}
		result[i] = value
	}
	return result, nil
}
