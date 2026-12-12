package mongo

import (
	"bytes"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

type mongoResultNormalizer struct {
	location     *time.Location
	ownedDecoded bool
}

func normalizeMongoDocument(document bson.M, primaryKey string) map[string]interface{} {
	return normalizeMongoDocumentWithAliasInLocation(document, primaryKey, primaryKey, time.UTC)
}

// normalizeMongoDocumentWithAliasInLocation 递归把 MongoDB 时间值转换到应用时区。
func normalizeMongoDocumentWithAliasInLocation(document bson.M, primaryKey string, modelPrimaryKey string, location *time.Location) map[string]interface{} {
	return mongoResultNormalizer{location: location}.document(document, nil, primaryKey, modelPrimaryKey)
}

// normalizeMongoDocumentInPlaceWithAliasInLocation 复用游标解码得到的顶层 map，减少大结果集逐行消费时的重复分配。
// document 由当前游标独占，调用方不得在回调结束后继续依赖其原始 BSON 形状。
func normalizeMongoDocumentInPlaceWithAliasInLocation(document bson.M, primaryKey string, modelPrimaryKey string, location *time.Location) map[string]interface{} {
	return mongoResultNormalizer{location: location}.document(document, document, primaryKey, modelPrimaryKey)
}

// 游标可复用刚解码的顶层容器；借用的文档和嵌套容器在新映射中规范化。
func (n mongoResultNormalizer) document(document, target bson.M, primaryKey, modelPrimaryKey string) map[string]interface{} {
	if target == nil {
		target = make(bson.M, len(document))
	}
	primaryValue, primaryExists := document[primaryKey]
	for key, value := range document {
		if primaryKey != modelPrimaryKey && key == primaryKey {
			continue
		}
		if isMongoIntrinsicKeyInModel(key, primaryKey) {
			if objectID, ok := value.(bson.ObjectID); ok {
				target[key] = objectID.Hex()
				continue
			}
		}
		target[key] = n.value(value)
	}
	if primaryKey != "" && modelPrimaryKey != "" && primaryKey != modelPrimaryKey {
		delete(target, primaryKey)
		if primaryExists {
			if objectID, ok := primaryValue.(bson.ObjectID); ok && primaryKey == "_id" {
				target[modelPrimaryKey] = objectID.Hex()
			} else {
				target[modelPrimaryKey] = n.value(primaryValue)
			}
		}
	}
	return map[string]interface{}(target)
}

func normalizeMongoValue(value interface{}) interface{} {
	return normalizeMongoValueInLocation(value, time.UTC)
}

// normalizeMongoValueInLocation 递归处理嵌套文档、数组及 BSON 原生时间。
func normalizeMongoValueInLocation(value interface{}, location *time.Location) interface{} {
	return mongoResultNormalizer{location: location}.value(value)
}

func (n mongoResultNormalizer) binary(data []byte) []byte {
	if n.ownedDecoded {
		return data
	}
	return bytes.Clone(data)
}

func (n mongoResultNormalizer) value(value interface{}) interface{} {
	if n.location == nil {
		n.location = time.UTC
	}
	switch typed := value.(type) {
	case time.Time:
		return typed.In(n.location)
	case *time.Time:
		if typed == nil {
			return (*time.Time)(nil)
		}
		converted := typed.In(n.location)
		return &converted
	case bson.DateTime:
		return time.UnixMilli(int64(typed)).In(n.location)
	case bson.ObjectID:
		return typed
	case bson.Binary:
		typed.Data = n.binary(typed.Data)
		return typed
	case bson.M:
		return n.document(typed, nil, "", "")
	case map[string]interface{}:
		return n.document(bson.M(typed), nil, "", "")
	case bson.D:
		result := make(map[string]interface{}, len(typed))
		for _, element := range typed {
			result[element.Key] = n.value(element.Value)
		}
		return result
	case bson.A:
		return n.array(typed)
	case []interface{}:
		return n.array(typed)
	case []byte:
		return n.binary(typed)
	default:
		return value
	}
}

func (n mongoResultNormalizer) array(source []any) []any {
	result := source
	// 数组始终规范化为非 nil 的 []any，包括自定义解码器返回的 nil 切片。
	if !n.ownedDecoded || source == nil {
		result = make([]any, len(source))
	}
	for i, item := range source {
		result[i] = n.value(item)
	}
	return result
}
