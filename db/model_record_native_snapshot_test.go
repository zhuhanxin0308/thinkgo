package db

import (
	"fmt"
	"reflect"
	"testing"
)

func TestTransformedNativeModelRecordSnapshotRetainsByteShapes(t *testing.T) {
	query := newModelScanQuery()
	if err := query.model.Getter("payload", func(value any, _ map[string]any) any {
		value.([]byte)[0] = 9
		return value
	}); err != nil {
		t.Fatal(err)
	}
	data := []byte{1, 2, 3}
	empty := make([]byte, 0, 8)
	var missing []byte
	rows := []map[string]any{nil, {
		"id": int64(7), "payload": data[:2], "alias": data[:2:2],
		"short": data[:1], "empty": empty, "missing": missing,
	}}
	mapped, raw, err := query.prepareRecordRows(rows, true)
	if err != nil {
		t.Fatal(err)
	}
	if raw[0] != nil || mapped[1]["payload"].([]byte)[0] != 9 || raw[1]["id"] != int64(7) {
		t.Fatalf("失去 nil 行或原始记录绑定: %#v", raw)
	}
	row := raw[1]
	payload, alias, short := row["payload"].([]byte), row["alias"].([]byte), row["short"].([]byte)
	if payload[0] != 1 || cap(payload) != len(payload) || short[0] != 1 {
		t.Fatalf("快照未保留变换前的视图: %v %v", payload, short)
	}
	payload[0] = 6
	if alias[0] != 6 || short[0] != 1 || data[0] != 9 {
		t.Fatalf("相同视图应共享，其他长度及输入应独立：%v %v %v", alias, short, data)
	}
	if cloned := row["empty"].([]byte); cloned == nil || cap(cloned) != 0 {
		t.Fatalf("非 nil 空切片丢失或保留了容量: %#v, cap=%d", cloned, cap(cloned))
	}
	if cloned := row["missing"].([]byte); cloned != nil {
		t.Fatalf("nil 字节切片变成 %#v", cloned)
	}
}

func TestTransformedNativeModelSaveUsesOriginalLateSelectedKey(t *testing.T) {
	type activeRecord struct {
		*Model
		Code    []byte
		Name    string
		Payload []byte
	}
	connection := &modelBusinessConnection{
		rows:        []map[string]any{{"id": int64(7), "code": []byte("original"), "name": "before", "payload": []byte{1}}},
		updateCount: 1,
	}
	model := NewModel(NewDB(connection), "records")
	if err := model.Getter("payload", func(value any, row map[string]any) any {
		model.PrimaryKey("code")
		row["code"].([]byte)[0] = 'O'
		return value
	}); err != nil {
		t.Fatal(err)
	}
	var rows []*activeRecord
	if err := model.Query().Select(&rows); err != nil || len(rows) != 1 {
		t.Fatalf("查询活动记录失败：%v, %v", rows, err)
	}
	if got := string(rows[0].Code); got != "Original" {
		t.Fatalf("展示行没有收到变换：%q", got)
	}
	rows[0].Name = "changed"
	if err := rows[0].SaveFields("name"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(connection.lastWhereArgs, []any{[]byte("original")}) ||
		!reflect.DeepEqual(connection.updateData, map[string]any{"name": "changed"}) {
		t.Fatalf("保存没有使用变换前的主键与指定列：%#v %#v", connection.lastWhereArgs, connection.updateData)
	}
}

func BenchmarkTransformedNativeModelRecordSnapshot(b *testing.B) {
	for _, size := range []int{64, 1024} {
		b.Run(fmt.Sprintf("payload_%d", size), func(b *testing.B) {
			query := newModelScanQuery()
			if err := query.model.Getter("name", func(value any, _ map[string]any) any { return value }); err != nil {
				b.Fatal(err)
			}
			rows := make([]map[string]any, 64)
			for index := range rows {
				rows[index] = map[string]any{
					"id": int64(index + 1), "name": "item", "payload": make([]byte, size),
					"rank": int64(index), "published": true, "note": nil,
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				mapped, raw, err := query.prepareRecordRows(rows, true)
				if err != nil || len(mapped) != len(rows) || len(raw) != len(rows) {
					b.Fatalf("准备模型行失败: %v", err)
				}
			}
		})
	}
}
