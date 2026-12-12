package db

import (
	"database/sql/driver"
	"errors"
	"testing"
)

type snapshotReadCounter struct {
	Reads *int
	Fail  bool
}

func (v snapshotReadCounter) Value() (driver.Value, error) {
	(*v.Reads)++
	if v.Fail {
		return nil, errors.New("业务字段不可写")
	}
	return "已核验", nil
}

type snapshotWriteRecord struct {
	*Model
	ID      int64
	Payload []byte
	Check   snapshotReadCounter `thinkgo:"checked"`
}

func TestNewRecordUsesValidatedSnapshotForDirtyTracking(t *testing.T) {
	for _, create := range []bool{false, true} {
		database, raw := newModelScanSQLite(t)
		if _, err := raw.Exec("CREATE TABLE uploads (id INTEGER PRIMARY KEY, payload BLOB, checked TEXT)"); err != nil {
			t.Fatal(err)
		}
		reads := 0
		record := &snapshotWriteRecord{Payload: []byte{1}, Check: snapshotReadCounter{Reads: &reads, Fail: true}}
		model, err := NewModelFor(t.Context(), database, record)
		if err != nil {
			t.Fatal(err)
		}
		model.Table("uploads").AutoTimestamp(false)
		if err := model.Setter("checked", func(any, map[string]any) any {
			if reads != 1 {
				t.Errorf("首次插入设置器执行前，同一字段读了 %d 次", reads)
			}
			return "已核验"
		}); err != nil {
			t.Fatal(err)
		}
		write := func() error {
			if create {
				return model.Create(record)
			}
			return model.Save()
		}
		if err := write(); !errors.Is(err, ErrInvalidModel) || record.ID != 0 {
			t.Fatalf("无效字段应在插入前被拒绝：%v，主键 %d", err, record.ID)
		}
		reads = 0
		record.Check.Fail = false
		if err := model.On(ModelAfterInsert, func(map[string]any) bool {
			record.Payload[0] = 2
			return true
		}); err != nil {
			t.Fatal(err)
		}
		if err := write(); err != nil {
			t.Fatal(err)
		}
		checkPayload := func(want byte) {
			t.Helper()
			var value []byte
			if err := raw.QueryRow("SELECT payload FROM uploads WHERE id = ?", record.ID).Scan(&value); err != nil || len(value) != 1 || value[0] != want {
				t.Fatalf("写后修改与提交快照混同：%v，期望 %d，错误 %v", value, want, err)
			}
		}
		checkPayload(1)
		if err := model.Save(); err != nil {
			t.Fatal(err)
		}
		checkPayload(2)
	}
}

func TestNoWriteListenerValidatesAndDetachesSetterData(t *testing.T) {
	model := NewModel(NewDB(&mockConnection{}), "uploads")
	for _, input := range [][]byte{nil, {}, {1}} {
		row, allowed, err := model.dispatchBeforeEvent(ModelBeforeInsert, map[string]any{"payload": input})
		if err != nil || !allowed {
			t.Fatal(err)
		}
		result := row["payload"].([]byte)
		if (input == nil) != (result == nil) || len(input) != len(result) {
			t.Fatalf("二进制空值发生变化：%#v", result)
		}
		if len(input) > 0 {
			result[0]++
			if input[0] != 1 {
				t.Fatal("无监听器的结果仍与设置器载荷共享字节")
			}
		}
	}
	cyclic := map[string]any{}
	cyclic["next"] = cyclic
	if err := model.Setter("payload", func(any, map[string]any) any { return cyclic }); err != nil {
		t.Fatal(err)
	}
	if _, err := model.Insert(map[string]any{"payload": "原始值"}); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("无监听器时仍应拒绝设置器引入的环：%v", err)
	}
}

type benchmarkBinaryRecord struct {
	*Model
	ID      int64
	Payload []byte
}

func BenchmarkModelBinaryWriteSnapshot(b *testing.B) {
	const binarySize = 1 << 20
	payload := make([]byte, binarySize)
	for _, method := range []string{"Save", "Create", "BeforeInsert"} {
		b.Run(method, func(b *testing.B) {
			database := NewDB(&mockConnection{})
			defer database.Close()
			model := NewModel(database, "uploads")
			data := map[string]any{"payload": payload}
			b.ReportAllocs()
			for b.Loop() {
				if method == "BeforeInsert" {
					row, allowed, err := model.dispatchBeforeEvent(ModelBeforeInsert, data)
					if err != nil || !allowed || len(row["payload"].([]byte)) != binarySize {
						b.Fatal("写前事件返回无效结果", err)
					}
					continue
				}
				record := &benchmarkBinaryRecord{ID: 1, Payload: payload}
				writer, err := NewModelFor(b.Context(), database, record)
				if err != nil {
					b.Fatal(err)
				}
				if method == "Create" {
					err = writer.Create(record)
				} else {
					err = writer.Save()
				}
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
