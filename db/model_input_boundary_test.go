package db

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"testing"
	"time"
)

func TestSQLiteRelationsMatchSignedZero(t *testing.T) {
	for _, reversed := range []bool{false, true} {
		database, raw := newModelScanSQLite(t)
		parent, child := "0.0", "-0.0"
		if reversed {
			parent, child = child, parent
		}
		for _, statement := range []string{
			"CREATE VIEW parents AS SELECT " + parent + " AS id",
			"CREATE VIEW matches AS SELECT " + child + " AS id",
			"CREATE VIEW pivot AS SELECT " + child + " AS parent_id, " + parent + " AS match_id",
		} {
			if _, err := raw.Exec(statement); err != nil {
				t.Fatal(err)
			}
		}
		model, related := NewModel(database, "parents"), NewModel(database, "matches")
		for _, err := range []error{
			model.DefineHasOne("one", related, "id", "id"), model.DefineHasMany("many", related, "id", "id"),
			model.DefineBelongsTo("owner", related, "id", "id"),
			model.DefineBelongsToMany("items", related, "pivot", "parent_id", "match_id", "id"),
		} {
			if err != nil {
				t.Fatal(err)
			}
		}
		row, err := model.With("one", "many", "owner", "items").FindMap()
		if err != nil {
			t.Fatal(err)
		}
		if math.Signbit(row["id"].(float64)) != reversed {
			t.Fatal("关联读取改变了父行原始符号")
		}
		for _, field := range []string{"one", "owner", "many", "items"} {
			var result map[string]any
			switch v := row[field].(type) {
			case map[string]any:
				result = v
			case []map[string]any:
				if len(v) == 1 {
					result = v[0]
				}
			}
			key, ok := result["id"].(float64)
			if !ok || math.Signbit(key) == reversed {
				t.Errorf("%s 没有返回符号相反的关联零值：%v", field, row[field])
			}
		}
	}
	type amount float32
	positive, _, _ := relationValueKey(amount(0))
	negative, _, _ := relationValueKey(amount(math.Copysign(0, -1)))
	if positive != negative {
		t.Errorf("具名的浮点零值键不同：%s 和 %s", positive, negative)
	}
}

func TestImmediateRelationBatchesKeepDatabaseCollation(t *testing.T) {
	database, raw := newModelScanSQLite(t)
	const budget = 999
	for _, statement := range []string{
		"CREATE TABLE roles (id TEXT PRIMARY KEY COLLATE NOCASE, delete_time INTEGER)",
		"CREATE TABLE pivot (account_id INTEGER, role_id TEXT)",
		"WITH RECURSIVE nums(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM nums WHERE i < 1000) INSERT INTO roles SELECT printf('R%04d', i), NULL FROM nums",
		"INSERT INTO pivot SELECT 1, lower(id) FROM roles",
		"INSERT INTO pivot VALUES(1, 'R0001'),(1, 'r0002'),(1, NULL)",
		"UPDATE roles SET delete_time = 1 WHERE id = 'R0002'",
	} {
		if _, err := raw.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	roles := NewModel(database, "roles").SoftDelete()
	calls := 0
	if err := roles.Getter("id", func(value any, _ map[string]any) any {
		calls++
		return "角色-" + value.(string)
	}); err != nil {
		t.Fatal(err)
	}
	found, err := NewModel(database, "accounts").BelongsToMany(roles, "pivot", "account_id", "role_id", 1)
	if err != nil || len(found) != budget || calls != len(found) {
		t.Fatalf("跨批角色列表错误：%d 行，获取器 %d 次，错误 %v", len(found), calls, err)
	}
	seen := map[string]bool{}
	for _, row := range found {
		key := row["id"].(string)
		if seen[key] || key == "角色-R0002" {
			t.Fatalf("重复挂载或未过滤软删除角色：%s", key)
		}
		seen[key] = true
	}
	if !seen["角色-R0001"] || !seen["角色-R1000"] {
		t.Fatal("SQL 排序规则匹配的首尾角色缺失")
	}
}

func TestImmediateRelationBudgetInsideTransaction(t *testing.T) {
	database, raw := newModelScanSQLite(t)
	budget := maxQueryArgumentsForBuilder(databaseQueryBuilder(database))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, statement := range []string{
		"CREATE TABLE projects (id INTEGER PRIMARY KEY)",
		"CREATE TABLE account_project (account_id INTEGER, project_id INTEGER)",
	} {
		if _, err := raw.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := database.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// 关联记录只存在于未提交的事务，第二阶段的每个批次都必须继承该事务。
	if _, err := tx.ExecuteContext(ctx, "WITH RECURSIVE ids(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM ids WHERE i < ?) INSERT INTO projects SELECT i FROM ids", budget+2); err != nil {
		t.Fatal(err)
	}
	accounts := NewModel(database, "accounts").WithContext(ctx).WithTx(tx)
	projects := NewModel(database, "projects")
	for _, limit := range []int{budget - 1, budget, budget + 1, budget + 2} {
		if _, err := tx.ExecuteContext(ctx, "INSERT INTO account_project SELECT ?, id FROM projects WHERE id <= ?", limit, limit); err != nil {
			t.Fatal(err)
		}
		rows, err := accounts.BelongsToMany(projects, "account_project", "account_id", "project_id", limit)
		if err != nil || len(rows) != limit {
			t.Fatalf("事务内 %d 个关联项目只返回 %d 行，错误 %v", limit, len(rows), err)
		}
		seen := make(map[int64]bool, limit)
		for _, row := range rows {
			id := row["id"].(int64)
			if id < 1 || id > int64(limit) || seen[id] {
				t.Fatalf("事务内项目 ID 超出范围或重复：%d", id)
			}
			seen[id] = true
		}
	}
	if _, err := tx.ExecuteContext(ctx, "DROP TABLE projects"); err != nil {
		t.Fatal(err)
	}
	if rows, err := accounts.BelongsToMany(projects, "account_project", "account_id", "project_id", budget+2); err == nil || rows != nil {
		t.Fatalf("第二阶段执行失败应返回错误且不交付部分结果：%d, %v", len(rows), err)
	}
}

type sliceReportRecord struct {
	*Model
	ID      int64
	Payload []any
}

func TestBoundModelAcceptsAcyclicSliceViews(t *testing.T) {
	database, raw := newModelScanSQLite(t)
	if _, err := raw.Exec("CREATE TABLE reports(id INTEGER PRIMARY KEY, payload TEXT)"); err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int{0, 1} {
		payload := []any{"leaf", nil}
		payload[1] = payload[:limit]
		record := &sliceReportRecord{Payload: payload}
		model, err := NewModelFor(t.Context(), database, record)
		if err != nil {
			t.Fatal(err)
		}
		model.Table("reports").AutoTimestamp(false)
		if err := model.Setter("payload", func(value any, _ map[string]any) any {
			data, err := json.Marshal(value)
			if err != nil {
				t.Error(err)
			}
			return string(data)
		}); err != nil {
			t.Fatal(err)
		}
		if err := record.Save(); err != nil {
			t.Fatalf("无环短视图无法保存：%v", err)
		}
		payload[0] = "changed"
		if err := record.Save(); err != nil {
			t.Fatal(err)
		}
		want, _ := json.Marshal(payload)
		got, err := database.Table("reports").Where("id = ?", record.ID).Value("payload")
		if err != nil || got != string(want) {
			t.Fatalf("原地修改后脏字段错误：%v，期望 %s，错误 %v", got, want, err)
		}
		payload[1] = payload
		if err := record.Save(); !errors.Is(err, ErrInvalidModel) {
			t.Fatalf("真正的切片环应被拒绝：%v", err)
		}
	}
}

func TestWithSearchHasOnePrivatePayloadPerCallback(t *testing.T) {
	model := NewModel(NewDB(&mockConnection{}), "orders")
	input := map[string]any{"ids": []int{3, 1, 2}, "first": true}
	if err := model.Searcher("ids", func(q *Query, value any, data map[string]any) *Query {
		slices.Sort(value.([]int))
		if data["ids"].([]int)[0] != 1 {
			t.Error("回调的 value 与 data 来自不同副本")
		}
		return q.Where("id = ?", value.([]int)[0])
	}); err != nil {
		t.Fatal(err)
	}
	if err := model.Searcher("first", func(q *Query, _ any, data map[string]any) *Query {
		first := data["ids"].([]int)[0]
		data["ids"].([]int)[0] = 9
		return q.Where("preferred = ?", first)
	}); err != nil {
		t.Fatal(err)
	}
	for i, fields := range [][]string{{"ids", "first"}, {"first", "ids"}} {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			_, got, err := model.WithSearch(fields, input).PrepareQuery().BuildSelectSQL()
			if err != nil {
				t.Fatal(err)
			}
			want := []any{1, 3}
			if i == 1 {
				want = []any{3, 1}
			}
			if !slices.Equal(got, want) || !slices.Equal(input["ids"].([]int), []int{3, 1, 2}) {
				t.Errorf("回调之间传播了修改：绑定参数 %v，输入 %v", got, input)
			}
		})
	}
}
