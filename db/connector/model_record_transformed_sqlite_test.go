package connector

import (
	"context"
	"errors"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/db"
)

// A transformed key can be another real row's key: a successful write alone is not enough.
func TestSQLiteTransformedSelectKeepsOriginalIdentityThroughSaveDeleteRestore(t *testing.T) {
	database := newSqliteTestDB(t)
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.Execute("CREATE TABLE g5_records (id INTEGER PRIMARY KEY, name TEXT NOT NULL, delete_time INTEGER)"); err != nil {
		t.Fatal(err)
	}
	// Keeping another row already trashed detects an incorrect restore of all trashed rows.
	const unrelatedDeletedAt int64 = 123
	if _, err := database.Execute(
		"INSERT INTO g5_records (id, name, delete_time) VALUES (11, 'untouched', NULL), (22, 'target', NULL), (44, 'already deleted', ?)",
		unrelatedDeletedAt,
	); err != nil {
		t.Fatal(err)
	}

	model, err := db.NewModelFor(context.Background(), database, &sqliteLifecycleRecord{})
	if err != nil {
		t.Fatal(err)
	}
	model.Table("g5_records").AutoTimestamp(false).SoftDelete()
	if err := model.Getter("id", func(value any, _ map[string]any) any {
		return int64(33) - value.(int64) // The visible keys are 22 and 11, respectively.
	}); err != nil {
		t.Fatal(err)
	}

	var records []*sqliteLifecycleRecord
	if err := model.Order("id ASC").Select(&records); err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 || records[0] == nil || records[1] == nil ||
		records[0].ID != 22 || records[0].Name != "untouched" ||
		records[1].ID != 11 || records[1].Name != "target" || records[1].Model == nil {
		t.Fatalf("unexpected transformed selection: %#v", records)
	}
	target := records[1]

	// Read the unfiltered table without model getters or soft-delete scopes at every step.
	checkRows := func(step, name string, deletedAt any) {
		t.Helper()
		rows, err := database.Query("SELECT id, name, delete_time FROM g5_records ORDER BY id ASC")
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if len(rows) != 3 || rows[0]["id"] != int64(11) || rows[0]["name"] != "untouched" ||
			rows[0]["delete_time"] != nil || rows[1]["id"] != int64(22) ||
			rows[1]["name"] != name || rows[1]["delete_time"] != deletedAt ||
			rows[2]["id"] != int64(44) || rows[2]["name"] != "already deleted" || rows[2]["delete_time"] != unrelatedDeletedAt {
			t.Fatalf("%s: expected both untouched rows and target (%q, %v), got %#v", step, name, deletedAt, rows)
		}
		if target.ID != 11 {
			t.Fatalf("%s: visible id changed from 11 to %d", step, target.ID)
		}
	}
	checkRows("select", "target", nil)
	target.Name = "saved"
	if err := target.Save(); err != nil {
		t.Fatal(err)
	}
	checkRows("save", "saved", nil)
	if err := target.Delete(); err != nil {
		t.Fatal(err)
	}
	if target.DeleteTime == nil || *target.DeleteTime == 0 {
		t.Fatal("soft delete did not update the target's timestamp")
	}
	stamp := *target.DeleteTime
	checkRows("delete", "saved", stamp)
	target.Name = "pending"
	if err := target.Save(); !errors.Is(err, db.ErrModelRecordMissing) {
		t.Fatalf("save before restore: expected ErrModelRecordMissing, got %v", err)
	}
	checkRows("rejected save", "saved", stamp)
	if err := target.Restore(); err != nil {
		t.Fatal(err)
	}
	if target.DeleteTime != nil {
		t.Fatal("restore did not clear the target's timestamp")
	}
	checkRows("restore", "saved", nil)
	if err := target.Save(); err != nil {
		t.Fatal(err)
	}
	checkRows("save after restore", "pending", nil)
}
