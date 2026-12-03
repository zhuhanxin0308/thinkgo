package db

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

type settlementRecord struct {
	*Model
	ID                     int64
	Payload                []byte
	Guard                  recordUpdateGuard
	CreateTime, UpdateTime int64
	DeleteTime             *int64
}

type settlementDB struct {
	recordLifecycleConnection
	writes int
	after  func()
}

func (c *settlementDB) settled() {
	c.writes++
	if c.after != nil {
		c.after()
	}
}
func (c *settlementDB) Insert(ctx context.Context, r InsertRequest) (InsertResult, error) {
	res, err := c.recordLifecycleConnection.Insert(ctx, r)
	if err == nil {
		c.settled()
	}
	return res, err
}
func (c *settlementDB) Update(ctx context.Context, r UpdateRequest) (UpdateResult, error) {
	res, err := c.recordLifecycleConnection.Update(ctx, r)
	if err == nil {
		c.settled()
	}
	return res, err
}

func prepareSettlement(tb testing.TB, action string, payload []byte) (*settlementRecord, *settlementDB, func() error) {
	tb.Helper()
	record := &settlementRecord{Payload: payload}
	conn := new(settlementDB)
	m, err := NewModelFor(tb.Context(), NewDB(conn), record)
	if err != nil {
		tb.Fatal(err)
	}
	m.SoftDelete().AutoTimestamp(true)
	switch action {
	case "Save":
		return record, conn, func() error { return record.Save() }
	case "Create":
		return record, conn, func() error { return m.Create(record) }
	}
	if err := record.Save(); err != nil {
		tb.Fatal(err)
	}
	if action == "Delete" {
		return record, conn, func() error { return record.Delete() }
	}
	if err := record.Delete(); err != nil {
		tb.Fatal(err)
	}
	return record, conn, record.Restore
}

func TestModelWriteSettlementOnlyPublishesGeneratedFields(t *testing.T) {
	for _, action := range []string{"Save", "Create", "Delete", "Restore"} {
		t.Run(action, func(t *testing.T) {
			for _, payload := range [][]byte{nil, {}, {1, 2}} {
				r, c, write := prepareSettlement(t, action, payload)
				c.after = func() { r.Payload = []byte{77, 88} }
				if err := write(); err != nil {
					t.Fatal(err)
				}
				c.after = nil
				if r.ID == 0 || r.CreateTime == 0 || r.UpdateTime == 0 || (r.DeleteTime != nil) != (action == "Delete") {
					t.Fatalf("生成字段未同步: %+v", r)
				}
				if action == "Delete" {
					if err := r.Restore(); err != nil {
						t.Fatal(err)
					}
				}
				c.lastData = nil
				if err := r.Save(); err != nil {
					t.Fatal(err)
				}
				written, _ := c.lastData["payload"].([]byte)
				if !bytes.Equal(written, []byte{77, 88}) {
					t.Fatalf("写后修改被错误标为已保存: %v", written)
				}
			}
			r, c, write := prepareSettlement(t, action, []byte{1})
			c.after = func() { r.Guard.Invalid = true }
			if err := write(); !errors.Is(err, ErrPartialWrite) || !errors.Is(err, errRecordUpdateGuard) {
				t.Fatalf("未保留写后验证错误: %v", err)
			}
			n := c.writes
			r.Guard.Invalid = false
			c.after = nil
			if err := write(); !errors.Is(err, ErrPartialWrite) || n != c.writes {
				t.Fatalf("允许重放不确定写入: %v", err)
			}
		})
	}
}

func BenchmarkModelWriteSettlement(b *testing.B) {
	payload := make([]byte, 1<<20)
	b.Run("Create", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _, write := prepareSettlement(b, "Create", payload)
			if err := write(); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("DeleteRestore", func(b *testing.B) {
		r, _, _ := prepareSettlement(b, "Delete", payload)
		b.ReportAllocs()
		for b.Loop() {
			if err := r.Delete(); err != nil {
				b.Fatal(err)
			}
			if err := r.Restore(); err != nil {
				b.Fatal(err)
			}
		}
	})
}
