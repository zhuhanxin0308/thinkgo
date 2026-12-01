package db

import (
	"errors"
	"testing"
)

func TestReusableWhereBranchesBoundSoftDeleteSQLite(t *testing.T) {
	database, raw := newModelScanSQLite(t)
	_, err := raw.Exec(`INSERT INTO scan_records(id,display_name,score,created,delete_time) VALUES
		(1,'甲',10,CURRENT_TIMESTAMP,NULL), (2,'甲',20,CURRENT_TIMESTAMP,NULL),
		(3,'乙',20,CURRENT_TIMESTAMP,NULL), (4,'甲',20,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)
	if err != nil {
		t.Fatal(err)
	}
	model := NewModel(database, "scan_records").SoftDelete()
	query := model.WithTrashed().WhereFields(nil)
	for _, mutation := range []func() (int64, error){
		func() (int64, error) { return query.Update(map[string]any{"note": "不应写入"}) },
		query.Delete, query.ForceDelete, query.Restore,
	} {
		if count, err := mutation(); count != 0 || !errors.Is(err, ErrUnsafeFullTableMutation) {
			t.Fatalf("无业务条件的软删除模型写入未被阻止: count=%d err=%v", count, err)
		}
	}
	base := model.Where("display_name", "甲").WhereFields([][]any{{"id", ">", 0}, {"score", "=", 10}})
	both := base.WhereOr("score", 20)
	right := both.Where("score", 20)
	for _, check := range []struct {
		query *ModelQuery
		count int64
	}{{base, 1}, {both, 2}, {right, 1}} {
		if count, err := check.query.Count(); err != nil || count != check.count {
			t.Fatalf("真实数据库中的父子条件与软删除范围不符: count=%d want=%d err=%v", count, check.count, err)
		}
	}
	if count, err := right.Update(map[string]any{"note": "子分支"}); err != nil || count != 1 {
		t.Fatalf("子分支更新应只影响一条记录: count=%d err=%v", count, err)
	}
	if count, err := base.Delete(); err != nil || count != 1 {
		t.Fatalf("父查询删除应只影响原来匹配的记录: count=%d err=%v", count, err)
	}
	if count, err := both.Count(); err != nil || count != 1 {
		t.Fatalf("删除后复用 OR 分支应读取数据库现状: count=%d err=%v", count, err)
	}
	var updated, deleted int
	err = raw.QueryRow(`SELECT COUNT(CASE WHEN note='子分支' AND id=2 THEN 1 END),
		COUNT(CASE WHEN delete_time IS NOT NULL THEN 1 END) FROM scan_records`).Scan(&updated, &deleted)
	if err != nil || updated != 1 || deleted != 2 {
		t.Fatalf("模型变更不符合分支的实际范围: updated=%d deleted=%d err=%v", updated, deleted, err)
	}
}
