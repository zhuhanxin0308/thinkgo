package db

import (
	"database/sql/driver"
	"encoding/base64"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

// relationRow keeps database keys separate from the getter-transformed data
// exposed to callers. Eager-loading must always join on raw database values.
type relationRow struct {
	data    map[string]interface{}
	rawKeys map[string]interface{}
}

// relationComparableKey 是内部关联索引使用的可比较键接口，调用方只接收本函数返回的可比较值。
type relationComparableKey = interface{}

type relationBytesKey string
type relationTimeKey string

type relationFloatKey struct {
	typeName string
	text     string
}

func makeRelationRows(rows []map[string]interface{}, keyFields []string, query *ModelQuery) ([]relationRow, error) {
	result := make([]relationRow, len(rows))
	oracleDialect := query.isOracleDialect()
	for index, row := range rows {
		rawKeys := make(map[string]interface{}, len(keyFields))
		for _, field := range keyFields {
			_, value, exists := lookupModelColumn(row, field, oracleDialect)
			if !exists {
				return nil, fmt.Errorf("%w: 第 %d 行缺少关联字段 %q", ErrInvalidRelation, index, field)
			}
			cloned, err := cloneDatabaseValue(value)
			if err != nil {
				return nil, err
			}
			rawKeys[field] = cloned
		}
		data, err := cloneDatabaseMap(row)
		if err != nil {
			return nil, err
		}
		result[index] = relationRow{data: query.model.applyGetters(data, oracleDialect), rawKeys: rawKeys}
	}
	return result, nil
}

func selectRelationRows(query *ModelQuery, keyField string, keys []interface{}) ([]relationRow, error) {
	if err := query.validationError(); err != nil {
		return nil, err
	}
	rows, err := selectRelationKeyBatches(query.prepareQuery(), keyField, keys)
	if err != nil {
		return nil, err
	}
	return makeRelationRows(rows, []string{keyField}, query)
}

// selectRelationKeyBatches 按执行连接的参数预算预加载关联，保留已有条件和事务。
func selectRelationKeyBatches(query *Query, field string, keys []interface{}) ([]map[string]interface{}, error) {
	return selectRelationBatches(query, field, keys, false)
}

func selectRelationBatches(query *Query, field string, keys []interface{}, uniquePrimaryKeys bool) ([]map[string]interface{}, error) {
	if err := query.ensureValid(); err != nil {
		return nil, err
	}
	budget := maxQueryArgumentsForQuery(query) - query.argumentCount() - len(query.havingArgs)
	if len(keys) <= budget {
		return query.WhereIn(field, keys).Select()
	}
	if err := query.validateQueryArgumentAppend(1); err != nil {
		return nil, err
	}
	rows := make([]map[string]interface{}, 0)
	var seen map[relationComparableKey]bool
	if uniquePrimaryKeys {
		seen = make(map[relationComparableKey]bool)
	}
	oracleDialect := query.isOracleDialect()
	for batch := range slices.Chunk(keys, budget) {
		var batchKeys map[relationComparableKey]bool
		if !uniquePrimaryKeys {
			batchKeys = make(map[relationComparableKey]bool, len(batch))
			for _, value := range batch {
				key, usable, err := relationComparableValueKey(value)
				if err != nil {
					return nil, err
				}
				if usable {
					batchKeys[key] = true
				}
			}
		}
		found, err := query.WhereIn(field, batch).Select()
		if err != nil {
			return nil, err
		}
		for _, row := range found {
			value, exists := databaseResultField(row, field, oracleDialect)
			if !exists {
				return nil, fmt.Errorf("%w: 结果缺少关联字段 %q", ErrInvalidRelation, field)
			}
			key, usable, err := relationComparableValueKey(value)
			if err != nil {
				return nil, err
			}
			if !usable {
				continue
			}
			// 立即查询按返回的主键去重，保留排序规则或类型转换产生的匹配。
			// 预加载还需将记录挂回父行，只接收本批次的原始连接键。
			if uniquePrimaryKeys {
				if seen[key] {
					continue
				}
				seen[key] = true
			} else if !batchKeys[key] {
				continue
			}
			rows = append(rows, row)
		}
		if err := validateMaterializedRows(rows); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

func groupRawRelationRows(rows []relationRow, field string) (map[relationComparableKey][]map[string]interface{}, error) {
	grouped := make(map[relationComparableKey][]map[string]interface{})
	for index, row := range rows {
		value, exists := row.rawKeys[field]
		if !exists {
			return nil, fmt.Errorf("%w: 第 %d 行缺少原始关联字段 %q", ErrInvalidRelation, index, field)
		}
		key, usable, err := relationComparableValueKey(value)
		if err != nil {
			return nil, err
		}
		if usable {
			grouped[key] = append(grouped[key], row.data)
		}
	}
	return grouped, nil
}

func indexRawRelationRows(rows []relationRow, field string) (map[relationComparableKey]map[string]interface{}, error) {
	indexed := make(map[relationComparableKey]map[string]interface{})
	for index, row := range rows {
		value, exists := row.rawKeys[field]
		if !exists {
			return nil, fmt.Errorf("%w: 第 %d 行缺少原始关联字段 %q", ErrInvalidRelation, index, field)
		}
		key, usable, err := relationComparableValueKey(value)
		if err != nil {
			return nil, err
		}
		if !usable {
			continue
		}
		if _, duplicated := indexed[key]; duplicated {
			return nil, fmt.Errorf("%w: 关联唯一键 %q 重复", ErrInvalidRelation, field)
		}
		indexed[key] = row.data
	}
	return indexed, nil
}

func validateImmediateRelation(current, related *Model, identifiers ...string) error {
	if current == nil || related == nil {
		return fmt.Errorf("%w: 关联模型不能为空", ErrInvalidRelation)
	}
	if err := current.validationError(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRelation, err)
	}
	if err := related.validationError(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRelation, err)
	}
	for _, identifier := range identifiers {
		if err := validateIdentifier(identifier); err != nil {
			return fmt.Errorf("%w: 非法关联标识符 %q: %w", ErrInvalidRelation, identifier, err)
		}
	}
	return nil
}

func unwrapRelationKeyValue(value interface{}) (interface{}, bool, error) {
	for depth := 0; depth < maxDatabaseValueDepth; depth++ {
		if value == nil {
			return nil, false, nil
		}
		switch value.(type) {
		case string, bool, int64, int, float64, float32, []byte, time.Time:
			return value, true, nil
		}
		rv := reflect.ValueOf(value)
		if !rv.IsValid() {
			return nil, false, nil
		}
		if rv.Kind() == reflect.Pointer {
			if rv.IsNil() {
				return nil, false, nil
			}
			if valuer, ok := value.(driver.Valuer); ok {
				resolved, err := valuer.Value()
				if err != nil {
					return nil, false, fmt.Errorf("%w: %w", ErrInvalidRelation, err)
				}
				value = resolved
				continue
			}
			value = rv.Elem().Interface()
			continue
		}
		if valuer, ok := value.(driver.Valuer); ok {
			resolved, err := valuer.Value()
			if err != nil {
				return nil, false, fmt.Errorf("%w: %w", ErrInvalidRelation, err)
			}
			value = resolved
			continue
		}
		switch rv.Kind() {
		case reflect.String:
			return rv.String(), true, nil
		case reflect.Bool:
			return rv.Bool(), true, nil
		}
		return value, true, nil
	}
	return nil, false, fmt.Errorf("%w: 关联键嵌套层级过深", ErrInvalidRelation)
}

func resolveRelationKeyValue(value interface{}) (interface{}, bool, error) {
	unwrapped, present, err := unwrapRelationKeyValue(value)
	if err != nil || !present {
		return nil, false, err
	}
	_, usable, err := relationComparableValueKey(unwrapped)
	if err != nil || !usable {
		return nil, false, err
	}
	return unwrapped, true, nil
}

// 驱动可把同一父行映射多次放入结果；每个结果槽仍须能独立挂载关联。
// 只为重复的行复制映射外壳，首次替换时才分离驱动返回的切片。
func separateRelationParents(rows []map[string]any) []map[string]any {
	if len(rows) < 2 {
		return rows
	}
	seen := make(map[uintptr]bool, len(rows))
	var output []map[string]any
	for index, row := range rows {
		identity := reflect.ValueOf(row).Pointer()
		if seen[identity] {
			if output == nil {
				output = slices.Clone(rows)
			}
			output[index] = maps.Clone(row)
		}
		seen[identity] = true
	}
	if output == nil {
		return rows
	}
	return output
}

// 只有挂载关联可能覆盖后续连接键时，才单独保留主表的原始键槽。
// 保留不存在与 NULL 的区别，不复制与关联无关的业务列，也不提前求值。
func relationSourceRows(rows []map[string]any, names []string, definitions map[string]RelationDefinition, oracleDialect bool) []map[string]any {
	if len(names) < 2 {
		return rows
	}
	fields := make(map[string]bool, len(names))
	collision := false
	for index := len(names) - 1; index >= 0; index-- {
		relation, exists := definitions[names[index]]
		if !exists {
			continue
		}
		collision = collision || fields[relation.Name]
		field := relation.sourceKey()
		fields[field] = true
		if oracleDialect {
			// 大写结果键也可能被先挂载的同名关联覆盖。
			fields[strings.ToUpper(field)] = true
		}
	}
	if !collision {
		return rows
	}
	source := make([]map[string]any, len(rows))
	for index, row := range rows {
		keys := make(map[string]any, len(fields))
		for field := range fields {
			if value, exists := row[field]; exists {
				keys[field] = value
			}
		}
		source[index] = keys
	}
	return source
}

func collectRelationKeys(rows []map[string]interface{}, field string, oracleDialect bool) ([]interface{}, error) {
	seen := make(map[relationComparableKey]bool)
	keys := make([]interface{}, 0)
	for index, row := range rows {
		_, value, ok := lookupModelColumn(row, field, oracleDialect)
		if !ok {
			return nil, fmt.Errorf("%w: 第 %d 行缺少关联字段 %q", ErrInvalidRelation, index, field)
		}
		unwrapped, present, err := unwrapRelationKeyValue(value)
		if err != nil {
			return nil, err
		}
		if !present {
			continue
		}
		key, usable, err := relationComparableValueKey(unwrapped)
		if err != nil {
			return nil, err
		}
		if !usable || seen[key] {
			continue
		}
		seen[key] = true
		keys = append(keys, unwrapped)
	}
	return keys, nil
}

// relationFloatValueKey 统一校验并格式化关系键中的有限浮点数。
func relationFloatValueKey(typeName string, value float64, bitSize int) (string, bool, error) {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return "", false, fmt.Errorf("%w: 关联键不能使用非有限浮点数", ErrInvalidRelation)
	}
	// SQL 相等比较和 Go 浮点比较均将正零与负零视为同一个键。
	if value == 0 {
		return typeName + ":0", true, nil
	}
	return typeName + ":" + strconv.FormatFloat(value, 'g', -1, bitSize), true, nil
}

// relationComparableValueKey 按整数数值关联不同位宽的数据库列，并保持非整数类型独立。
func relationComparableValueKey(value interface{}) (relationComparableKey, bool, error) {
	var present bool
	var err error
	value, present, err = unwrapRelationKeyValue(value)
	if err != nil || !present {
		return nil, false, err
	}
	if binary, ok := value.([]byte); ok {
		return relationBytesKey(string(binary)), true, nil
	}
	if timestamp, ok := value.(time.Time); ok {
		return relationTimeKey(timestamp.UTC().Format(time.RFC3339Nano)), true, nil
	}
	switch typed := value.(type) {
	case string, bool, int64:
		return typed, true, nil
	case int:
		return int64(typed), true, nil
	case float32:
		key, _, err := relationFloatValueKey("float32", float64(typed), 32)
		if err != nil {
			return nil, false, err
		}
		return relationFloatKey{typeName: "float32", text: key}, true, nil
	case float64:
		key, _, err := relationFloatValueKey("float64", typed, 64)
		if err != nil {
			return nil, false, err
		}
		return relationFloatKey{typeName: "float64", text: key}, true, nil
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return reflected.Int(), true, nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		numeric := reflected.Uint()
		if numeric <= math.MaxInt64 {
			return int64(numeric), true, nil
		}
		return numeric, true, nil
	case reflect.Float32, reflect.Float64:
		key, _, err := relationFloatValueKey(reflected.Type().String(), reflected.Float(), reflected.Type().Bits())
		if err != nil {
			return nil, false, err
		}
		return relationFloatKey{typeName: reflected.Type().String(), text: key}, true, nil
	case reflect.Slice:
		if reflected.Type().Elem().Kind() == reflect.Uint8 {
			return relationBytesKey(string(reflected.Bytes())), true, nil
		}
		return nil, false, fmt.Errorf("%w: 不支持关联键类型 %T", ErrInvalidRelation, value)
	default:
		return nil, false, fmt.Errorf("%w: 不支持关联键类型 %T", ErrInvalidRelation, value)
	}
}

// relationValueKey 保留数据库键的具体类型，避免数字 1 与字符串 "1" 串联关联。
func relationValueKey(value interface{}) (string, bool, error) {
	if value == nil {
		return "", false, nil
	}
	if binary, ok := value.([]byte); ok {
		return "[]byte:" + base64.RawStdEncoding.EncodeToString(binary), true, nil
	}
	if timestamp, ok := value.(time.Time); ok {
		return "time.Time:" + timestamp.UTC().Format(time.RFC3339Nano), true, nil
	}
	switch typed := value.(type) {
	case string:
		return "string:" + typed, true, nil
	case bool:
		return "bool:" + strconv.FormatBool(typed), true, nil
	case int:
		return "int:" + strconv.Itoa(typed), true, nil
	case int8:
		return "int8:" + strconv.FormatInt(int64(typed), 10), true, nil
	case int16:
		return "int16:" + strconv.FormatInt(int64(typed), 10), true, nil
	case int32:
		return "int32:" + strconv.FormatInt(int64(typed), 10), true, nil
	case int64:
		return "int64:" + strconv.FormatInt(typed, 10), true, nil
	case uint:
		return "uint:" + strconv.FormatUint(uint64(typed), 10), true, nil
	case uint8:
		return "uint8:" + strconv.FormatUint(uint64(typed), 10), true, nil
	case uint16:
		return "uint16:" + strconv.FormatUint(uint64(typed), 10), true, nil
	case uint32:
		return "uint32:" + strconv.FormatUint(uint64(typed), 10), true, nil
	case uint64:
		return "uint64:" + strconv.FormatUint(typed, 10), true, nil
	case float32:
		return relationFloatValueKey("float32", float64(typed), 32)
	case float64:
		return relationFloatValueKey("float64", typed, 64)
	}
	reflected := reflect.ValueOf(value)
	typeName := reflected.Type().String()
	switch reflected.Kind() {
	case reflect.String:
		return typeName + ":" + reflected.String(), true, nil
	case reflect.Bool:
		return typeName + ":" + strconv.FormatBool(reflected.Bool()), true, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return typeName + ":" + strconv.FormatInt(reflected.Int(), 10), true, nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return typeName + ":" + strconv.FormatUint(reflected.Uint(), 10), true, nil
	case reflect.Float32, reflect.Float64:
		return relationFloatValueKey(typeName, reflected.Float(), reflected.Type().Bits())
	default:
		return "", false, fmt.Errorf("%w: 不支持关联键类型 %T", ErrInvalidRelation, value)
	}
}
