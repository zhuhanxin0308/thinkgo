package db

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestTransformedModelRowSnapshotsIsolateSharedBytesAcrossRows(t *testing.T) {
	for _, test := range []struct {
		name      string
		customRow bool
	}{
		{name: "native_rows"},
		{name: "native_and_custom_rows", customRow: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			query := newModelScanQuery()
			data := []byte{1, 2}
			original := bytes.Clone(data)
			if err := query.model.Getter("payload", func(value any, row map[string]any) any {
				if row["id"] == int64(1) {
					// Explicitly change the shared fixture even if the getter receives a copy.
					data[1] = 8
					value.([]byte)[0] = 9
				}
				return value
			}); err != nil {
				t.Fatal(err)
			}

			rows := []map[string]any{
				{"id": int64(1), "payload": data},
				{"id": int64(2), "payload": data},
			}
			if test.customRow {
				rows[1]["custom"] = []int64{7}
			}

			mapped, raw, err := query.prepareRecordRows(rows, true)
			if err != nil {
				t.Fatal(err)
			}
			first, second := raw[0]["payload"].([]byte), raw[1]["payload"].([]byte)
			if data[1] != 8 || mapped[0]["payload"].([]byte)[0] != 9 {
				t.Fatal("fixture did not exercise the getter and shared-source mutations")
			}
			if !bytes.Equal(first, original) || !bytes.Equal(second, original) {
				t.Fatalf("all rows must snapshot before getters: first=%v second=%v", first, second)
			}

			sourceBefore := bytes.Clone(data)
			first[0], first[1] = 6, 5
			if !bytes.Equal(second, original) || !bytes.Equal(data, sourceBefore) {
				t.Fatalf("first snapshot aliases another row or the source: second=%v source=%v", second, data)
			}
		})
	}
}

type g5SnapshotBoundaryConnection struct {
	borrowedPageConnection
	selectCalls int
}

func (c *g5SnapshotBoundaryConnection) Select(ctx context.Context, request SelectRequest) ([]map[string]any, error) {
	c.selectCalls++
	return c.borrowedPageConnection.Select(ctx, request)
}

func TestTransformedModelSelectRejectsUnsupportedLaterRowBeforePublishing(t *testing.T) {
	// Use passthrough rows so ModelQuery, not the fixture, rejects the unsupported value.
	source := &g5SnapshotBoundaryConnection{borrowedPageConnection: borrowedPageConnection{rows: []map[string]any{
		{"id": int64(77), "display_name": "prior first", "payload": []byte{4}},
		{"id": int64(78), "display_name": "prior second", "payload": []byte{5}, "private": int64(1)},
	}}}
	model := NewModel(NewDB(source), "records")
	getterCalls := 0
	if err := model.Getter("payload", func(value any, _ map[string]any) any {
		getterCalls++
		return value
	}); err != nil {
		t.Fatal(err)
	}

	query := model.Query()
	var target []*modelScanRecord
	if err := query.Select(&target); err != nil || source.selectCalls != 1 || getterCalls != 2 || len(target) != 2 {
		t.Fatalf("valid control failed: err=%v selects=%d getters=%d rows=%d", err, source.selectCalls, getterCalls, len(target))
	}
	backing, originalCapacity := target, cap(target)
	var original [2]struct {
		row     *modelScanRecord
		handle  *Model
		nested  *ModelScanEmbedded
		payload *byte
	}
	ids := [2]int64{77, 78}
	names := [2]string{"prior first", "prior second"}
	payloads := [2]byte{4, 5}
	for i, row := range target {
		if row == nil || row.Model == nil || row.Model.record == nil || row.ModelScanEmbedded == nil ||
			row.ID != ids[i] || row.Name != names[i] || len(row.Payload) != 1 || row.Payload[0] != payloads[i] {
			t.Fatalf("valid control did not bind expected active row %d: %#v", i, row)
		}
		original[i].row, original[i].handle, original[i].nested, original[i].payload =
			row, row.Model, row.ModelScanEmbedded, &row.Payload[0]
	}

	source.rows[0] = map[string]any{"id": int64(1), "display_name": "not published", "payload": []byte{9}}
	source.rows[1]["private"] = make(chan int)
	getterCalls = 0
	if err := query.Select(&target); !errors.Is(err, ErrInvalidQuery) || source.selectCalls != 2 {
		t.Fatalf("expected the later driver row to be rejected: err=%v selects=%d", err, source.selectCalls)
	}
	if getterCalls != 0 {
		t.Fatalf("later-row validation failed after invoking %d getters", getterCalls)
	}
	if len(target) != len(original) || cap(target) != originalCapacity || &target[0] != &backing[0] {
		t.Fatalf("failed query replaced the destination slice: %#v", target)
	}
	for i, row := range target {
		prior := original[i]
		if row != prior.row || backing[i] != prior.row || row.Model != prior.handle ||
			row.ModelScanEmbedded != prior.nested || row.ID != ids[i] || row.Name != names[i] ||
			len(row.Payload) != 1 || &row.Payload[0] != prior.payload || row.Payload[0] != payloads[i] {
			t.Fatalf("failed query modified the prior active row %d: %#v", i, row)
		}
	}
}
