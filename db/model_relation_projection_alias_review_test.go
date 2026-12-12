package db

import "testing"

// 验证用于联接的字段可以只来自投影别名，随后同名关联仍按数据库原值匹配。
func TestEagerRelationsPreserveProjectedAliasBeforeMount(t *testing.T) {
	database, raw := newModelScanSQLite(t)
	for _, statement := range []string{
		"CREATE TABLE accounts (id INTEGER PRIMARY KEY, organization INTEGER)",
		"CREATE TABLE details (account_id INTEGER PRIMARY KEY, label TEXT)",
		"CREATE TABLE organizations (id INTEGER PRIMARY KEY, label TEXT)",
		"INSERT INTO accounts VALUES (1, 12)",
		"INSERT INTO details VALUES (1, 'detail')",
		"INSERT INTO organizations VALUES (12, 'organization')",
	} {
		if _, err := raw.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	accounts := NewModel(database, "accounts")
	if err := accounts.DefineHasOne("org_key", NewModel(database, "details"), "account_id", "id"); err != nil {
		t.Fatal(err)
	}
	if err := accounts.DefineBelongsTo("company", NewModel(database, "organizations"), "org_key", "id"); err != nil {
		t.Fatal(err)
	}
	for _, names := range [][]string{{"org_key", "company"}, {"company", "org_key"}} {
		row, err := accounts.With(names...).Field("id, organization AS org_key").FindMap()
		if err != nil {
			t.Fatal(err)
		}
		for field, want := range map[string]string{"org_key": "detail", "company": "organization"} {
			child, ok := row[field].(map[string]any)
			if !ok || child["label"] != want {
				t.Fatalf("顺序 %v 的投影关联 %s 未正确挂载: %#v", names, field, row)
			}
		}
	}
}
