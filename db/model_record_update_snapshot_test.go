package db

import (
	"context"
	"database/sql/driver"
	"errors"
	"runtime"
	"testing"
)

type recordUpdatePayload struct {
	*Model
	ID         int64
	Name       string
	Payload    []byte
	Guard      recordUpdateGuard
	UpdateTime int64
}

type recordUpdateGuard struct{ Invalid bool }

var errRecordUpdateGuard = errors.New("业务值不可用")

func (v recordUpdateGuard) Value() (driver.Value, error) {
	if v.Invalid {
		return nil, errRecordUpdateGuard
	}
	return int64(1), nil
}

func newSnapshotUpdateRecord(tb testing.TB) (*recordUpdatePayload, *recordLifecycleConnection) {
	tb.Helper()
	conn := &recordLifecycleConnection{rows: []map[string]any{{"id": int64(7), "name": "before", "payload": make([]byte, modelBlobBenchmarkSize)}}}
	record := new(recordUpdatePayload)
	model, err := NewModelFor(context.Background(), NewDB(conn), record)
	if err != nil {
		tb.Fatal(err)
	}
	if found, err := model.Find(record); err != nil || !found {
		tb.Fatalf("加载带 BLOB 的记录失败: found=%t err=%v", found, err)
	}
	return record, conn
}

func TestPartialRecordUpdateAvoidsUnselectedBlobCopy(t *testing.T) {
	record, conn := newSnapshotUpdateRecord(t)
	record.AutoTimestamp(false)
	// 预热后取最小值，给其他分配留出半个 BLOB 的余量，仍能检出一次整段复制。
	const allocationBudget = modelBlobBenchmarkSize / 2
	saveName := func(name string) {
		record.Name = name
		if err := record.SaveFields("name"); err != nil {
			t.Fatal(err)
		}
		if len(conn.lastData) != 1 || conn.lastData["name"] != name {
			t.Fatal("局部更新没有只写入指定名称")
		}
	}
	saveName("warmup")
	var before, after runtime.MemStats
	smallest := ^uint64(0)
	for _, name := range []string{"first", "second", "third"} {
		runtime.ReadMemStats(&before)
		saveName(name)
		runtime.ReadMemStats(&after)
		smallest = min(smallest, after.TotalAlloc-before.TotalAlloc)
	}
	if smallest > allocationBudget {
		t.Fatalf("只保存名称时分配了 %d 字节，未选 BLOB 长度为 %d", smallest, len(record.Payload))
	}
}

func TestPartialRecordUpdateValidatesIdentityAndUnselectedValueBeforeWrite(t *testing.T) {
	record, conn := newSnapshotUpdateRecord(t)
	record.Name = "changed"
	record.ID++
	if err := record.SaveFields("name"); !errors.Is(err, ErrModelIdentityChanged) || conn.lastData != nil {
		t.Fatalf("局部更新未拒绝被修改的主键: %v", err)
	}
	record.ID--
	record.Guard.Invalid = true
	if err := record.SaveFields("name"); !errors.Is(err, errRecordUpdateGuard) || conn.lastData != nil {
		t.Fatalf("写入前未校验未选字段: %v", err)
	}
}

func TestPartialRecordUpdateStillValidatesUnwrittenValues(t *testing.T) {
	for _, timestamp := range []bool{false, true} {
		record, conn := newSnapshotUpdateRecord(t)
		record.AutoTimestamp(timestamp)
		if err := record.On(ModelAfterUpdate, func(map[string]any) bool {
			record.Guard.Invalid = true
			return true
		}); err != nil {
			t.Fatal(err)
		}
		record.Name = "written"
		if err := record.SaveFields("name"); !errors.Is(err, ErrPartialWrite) || !errors.Is(err, errRecordUpdateGuard) {
			t.Fatalf("已写入后发现未选字段无法取值，应报告部分写入: %v", err)
		}
		if conn.lastData["name"] != "written" || conn.lastData["payload"] != nil {
			t.Fatalf("实际写入的字段错误: %v", conn.lastData)
		}
		conn.lastData = nil
		record.Guard.Invalid = false
		if err := record.Save(); !errors.Is(err, ErrPartialWrite) || conn.lastData != nil {
			t.Fatalf("记录状态不确定时不得重放更新: %v", err)
		}
	}
}

func TestPartialRecordUpdateKeepsCallbackBlobDirtyAndTimestampClean(t *testing.T) {
	record, conn := newSnapshotUpdateRecord(t)
	record.AutoTimestamp(true)
	mutated := false
	if err := record.On(ModelAfterUpdate, func(map[string]any) bool {
		if !mutated {
			record.Payload[0] = 3
			mutated = true
		}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	record.Name = "saved"
	if err := record.SaveFields("name"); err != nil {
		t.Fatal(err)
	}
	if _, sent := conn.lastData["payload"]; sent || record.UpdateTime == 0 || record.record.original["update_time"] != record.UpdateTime {
		t.Fatalf("首次局部更新的 BLOB 或生成时间错误: sent=%t time=%d", sent, record.UpdateTime)
	}
	if err := record.Save(); err != nil {
		t.Fatal(err)
	}
	if persisted, ok := conn.lastData["payload"].([]byte); !ok || len(persisted) != len(record.Payload) || persisted[0] != 3 {
		t.Fatal("回调原地修改的 BLOB 未在下次保存时写入")
	}
	conn.lastData = nil
	if err := record.Save(); err != nil || conn.lastData != nil {
		t.Fatalf("已写入的 BLOB 或时间戳在后续保存时仍然脏: %v", err)
	}
}

func BenchmarkRecordSmallFieldUpdateWithBlob(b *testing.B) {
	for name, explicit := range map[string]bool{"Save": false, "SaveFields": true} {
		b.Run(name, func(b *testing.B) {
			record, _ := newSnapshotUpdateRecord(b)
			record.AutoTimestamp(false)
			b.ReportAllocs()
			for b.Loop() {
				if record.Name == "first" {
					record.Name = "second"
				} else {
					record.Name = "first"
				}
				var err error
				if explicit {
					err = record.SaveFields("name")
				} else {
					err = record.Save()
				}
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
