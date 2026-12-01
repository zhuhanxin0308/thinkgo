package db

import (
	"errors"
	"strings"
	"testing"
)

func TestInvalidConditionPreservesSurroundingORInErrorLog(t *testing.T) {
	database := NewDB(&mockConnection{})
	logger := &dbTestLogger{}
	database.SetLogger(logger)
	base := database.Table("orders").Where("tenant", 1)
	valid, _, err := base.WhereOr("status", 2).BuildSelectSQL()
	if err != nil {
		t.Fatal(err)
	}
	cyclic := make(map[string]any)
	cyclic["self"] = cyclic
	for _, invalid := range []*Query{
		base.WhereField("payload", "=", cyclic),
		base.WhereFields([][]any{{"invalid"}}),
	} {
		if _, _, err := invalid.WhereOr("status", 2).BuildSelectSQL(); !errors.Is(err, ErrInvalidQuery) {
			t.Fatalf("终端应报告原来的条件错误: %v", err)
		}
		if len(logger.errorCalls) != 1 {
			t.Fatalf("终端应为该操作记录一次错误: %d", len(logger.errorCalls))
		}
		fields := logger.errorCalls[0].ctx
		where, ok := fields["where"].([]string)
		if !ok || len(where) == 0 || fields["arg_count"] != 2 || !strings.HasSuffix(valid, " WHERE "+strings.Join(where, " AND ")) {
			t.Fatalf("错误日志改变了成功追加的 OR 条件: where=%v 有效条件=%s", where, valid)
		}
		logger.errorCalls = nil
	}
}

func TestFailedWhereSnapshotReportsOnlyAvailableBindings(t *testing.T) {
	database := NewDB(&mockConnection{})
	logger := &dbTestLogger{}
	database.SetLogger(logger)
	payload := make([]int, maxDatabaseValueNodes/2)
	query := database.Table("orders").Where("first", payload).Where("second", payload).Order("id")
	for index, branch := range []*Query{query, query.Where("tenant", 7)} {
		if _, _, err := branch.BuildSelectSQL(); !errors.Is(err, ErrInvalidQuery) {
			t.Fatalf("预计派生查询仍报告超预算错误: %v", err)
		}
		if len(logger.errorCalls) != 1 {
			t.Fatalf("错误日志应记录一次: %v", logger.errorCalls)
		}
		fields := logger.errorCalls[0].ctx
		where, ok := fields["where"].([]string)
		if !ok || len(where) != 2+index || fields["arg_count"] != index {
			t.Fatalf("快照失败后保留的条件或可用绑定数发生变化: %v", fields)
		}
		logger.errorCalls = nil
	}
}
