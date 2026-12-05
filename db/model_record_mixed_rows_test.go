package db

import (
	"context"
	"reflect"
	"testing"
)

func TestModelRecordRowsMixedShapes(t *testing.T) {
	for _, bind := range []bool{false, true} {
		q := newModelScanQuery()
		type sequence []int64
		values := sequence{7}
		rows := []map[string]any{{"payload": []byte("a")}, {"custom": values}, nil, {"id": int64(4)}}
		mapped, raw, err := q.prepareRecordRows(rows, bind)
		if err != nil {
			t.Fatal(err)
		}
		// Without transformations the native rows are read-only inputs shared until
		// the mapper copies fields into independently owned destinations.
		if reflect.ValueOf(raw[0]).Pointer() != reflect.ValueOf(rows[0]).Pointer() || reflect.ValueOf(raw[3]).Pointer() != reflect.ValueOf(rows[3]).Pointer() || raw[2] != nil {
			t.Fatalf("bind=%v: cloned untransformed native rows", bind)
		}
		values[0] = 9
		if mapped[1]["custom"].(sequence)[0] != 9 || raw[1]["custom"].(sequence)[0] != 7 {
			t.Fatalf("bind=%v: lost custom row isolation", bind)
		}
		if reflect.ValueOf(rows[1]).Pointer() == reflect.ValueOf(raw[1]).Pointer() {
			t.Fatal("custom row was not independently snapshotted")
		}
	}
}

type mixedReceiptConnection struct{ modelReceiptConnection }

func (c *mixedReceiptConnection) Select(ctx context.Context, req SelectRequest) ([]map[string]any, error) {
	rows, err := c.modelReceiptConnection.Select(ctx, req)
	if len(rows) > 0 {
		rows[len(rows)/2]["extension"] = []int64{1, 2}
	}
	return rows, err
}

func BenchmarkModelSelectMixedReceipts(b *testing.B) {
	database := NewDB(&mixedReceiptConnection{})
	b.Cleanup(func() {
		if err := database.Close(); err != nil {
			b.Fatal(err)
		}
	})
	query := NewModel(database, "receipts").Query()
	b.ReportAllocs()
	for b.Loop() {
		var rows []modelReceiptDTO
		if err := query.Select(&rows); err != nil || len(rows) != receiptPageSize || len(rows[len(rows)-1].Payload) != receiptBytes {
			b.Fatalf("Select: %v", err)
		}
	}
}
