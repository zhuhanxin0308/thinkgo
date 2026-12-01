package db

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

type repeatedParentConnection struct{ relationMockConnection }

func (c *repeatedParentConnection) Select(ctx context.Context, request SelectRequest) ([]map[string]any, error) {
	if request.Table() == "users" {
		row := map[string]any{"id": int64(1)}
		return []map[string]any{row, row}, nil
	}
	return c.relationMockConnection.Select(ctx, request)
}

func TestEagerSelfNamedRelationReadsOriginalKeyOfRepeatedParent(t *testing.T) {
	database := NewDB(&repeatedParentConnection{})
	t.Cleanup(func() { _ = database.Close() })
	users := NewModel(database, "users")
	if err := users.DefineHasOne("id", NewModel(database, "profiles"), "user_id", "id"); err != nil {
		t.Fatal(err)
	}
	rows, err := users.With("id").SelectMaps()
	if err != nil || len(rows) != 2 {
		t.Fatalf("同一父行多次出现时不能把已挂载的对象用作其主键: %v", err)
	}
	for _, row := range rows {
		profile, ok := row["id"].(map[string]any)
		if !ok || profile["id"] != int64(101) {
			t.Fatalf("未匹配重复父行原始主键: %#v", row)
		}
	}
	// 同一源行的两个结果都成功预加载后，调用方修改其中一个关联不得传到另一项。
	rows[0]["id"].(map[string]any)["bio"] = "已更改"
	if got := rows[1]["id"].(map[string]any)["bio"]; got != "张三简介" {
		t.Fatalf("修改第一项的预加载对象污染了第二项: %v", got)
	}
}

func TestSQLiteEagerRelationsReadOriginalJoinKeys(t *testing.T) {
	database, raw := newModelScanSQLite(t)
	for _, statement := range []string{
		"CREATE TABLE users (id INTEGER PRIMARY KEY, company_id INTEGER)",
		"CREATE TABLE profiles (id INTEGER PRIMARY KEY, user_id INTEGER)",
		"CREATE TABLE companies (id INTEGER PRIMARY KEY)",
		"CREATE TABLE memberships (user_id INTEGER, company_id INTEGER)",
		"INSERT INTO users VALUES (1, 10), (2, 11), (3, NULL)",
		"INSERT INTO profiles VALUES (20, 1)",
		"INSERT INTO companies VALUES (10), (11)",
		"INSERT INTO memberships VALUES (1, 10)",
	} {
		if _, err := raw.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	users := NewModel(database, "users")
	profiles := NewModel(database, "profiles")
	companies := NewModel(database, "companies")
	for _, err := range []error{
		users.DefineHasOne("company_id", profiles, "user_id", "id"),
		users.DefineBelongsTo("company", companies, "company_id", "id"),
		users.DefineHasMany("id", profiles, "user_id", "id"),
		users.DefineBelongsToMany("memberships", companies, "memberships", "user_id", "company_id", "id"),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	var first []map[string]any
	for _, names := range [][]string{
		{"company_id", "company", "id", "memberships"},
		{"memberships", "id", "company", "company_id"},
	} {
		rows, err := users.With(names...).Order("id ASC").SelectMaps()
		if err != nil || len(rows) != 3 {
			t.Fatalf("声明顺序 %v 读取主表失败: %v", names, err)
		}
		if first == nil {
			first = rows
		} else if !reflect.DeepEqual(first, rows) {
			t.Fatalf("变更声明顺序改变了主表关联匹配: %#v != %#v", first, rows)
		}
		profile, ok := rows[0]["company_id"].(map[string]any)
		if !ok || profile["id"] != int64(20) {
			t.Fatalf("显式同名关联应覆盖输出列: %#v", rows[0])
		}
		for i, id := range []int64{10, 11} {
			company, ok := rows[i]["company"].(map[string]any)
			if !ok || company["id"] != id {
				t.Fatalf("第 %d 行未按原始 company_id 匹配: %#v", i, rows[i])
			}
		}
		memberships := rows[0]["memberships"].([]map[string]any)
		if len(memberships) != 1 || memberships[0]["id"] != int64(10) {
			t.Fatalf("多对多未按原始主键匹配: %#v", rows[0])
		}
		if got, ok := rows[2]["company"].(map[string]any); !ok || got != nil {
			t.Fatalf("NULL 外键应挂载空单关联: %#v", rows[2])
		}
		if got, ok := rows[2]["id"].([]map[string]any); !ok || got == nil || len(got) != 0 {
			t.Fatalf("无子行时仍应挂载空集合: %#v", rows[2])
		}
	}
	if _, err := users.With("company_id", "company").Field("id").Where("id", 1).FindMap(); !errors.Is(err, ErrInvalidRelation) {
		t.Fatalf("前一个关联的输出不能充当缺失的投影键: %v", err)
	}
	type projection struct {
		ID      int64
		Profile *modelScanNameDTO `thinkgo:"company_id,readonly"`
		Company *modelScanNameDTO `thinkgo:"company,readonly"`
	}
	var dto projection
	found, err := users.With("company_id", "company").Where("id", 1).Find(&dto)
	if err != nil || !found || dto.Profile == nil || dto.Profile.ID != 20 || dto.Company == nil || dto.Company.ID != 10 {
		t.Fatalf("只读投影与动态映射应使用相同主表键: %#v, %v", dto, err)
	}
}
