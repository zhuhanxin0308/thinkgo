package db

import (
	"database/sql/driver"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
)

func TestGroupedScalarAggregatesUseFilteredRows(t *testing.T) {
	database, raw := newModelScanSQLite(t)
	_, err := raw.Exec(`CREATE TABLE sales(category TEXT, amount INTEGER, active INTEGER);
		INSERT INTO sales VALUES ('a', 10, 1), ('a', 20, 1), ('b', 100, 1), ('b', 999, 0)`)
	if err != nil {
		t.Fatal(err)
	}

	// 两组行数不同，全部明细的平均数与各组平均数的算术平均不同。
	type aggregates interface {
		Sum(string) (float64, error)
		Avg(string) (float64, error)
		Min(string) (float64, error)
		Max(string) (float64, error)
	}
	plain := database.Table("sales").Where("active", 1)
	grouped := plain.Group("category")
	model := NewModel(database, "sales").Query().Where("active", 1).Group("category")
	for _, tc := range []struct {
		name  string
		query aggregates
		want  [4]float64
	}{
		{"未分组", plain, [4]float64{130, 130.0 / 3, 10, 100}},
		{"分组升序", grouped.Order("category ASC"), [4]float64{130, 130.0 / 3, 10, 100}},
		{"分组降序", grouped.Order("category DESC"), [4]float64{130, 130.0 / 3, 10, 100}},
		{"模型及显式一行", model.Order("category ASC").Limit(1), [4]float64{130, 130.0 / 3, 10, 100}},
		{"仅一组", grouped.Where("category", "a"), [4]float64{30, 15, 10, 20}},
		{"无匹配明细", grouped.Where("category", "none"), [4]float64{}},
		{"整体通过聚合条件", grouped.Having("SUM(amount) > ?", 110), [4]float64{130, 130.0 / 3, 10, 100}},
		{"整体未通过聚合条件", grouped.Having("SUM(amount) < ?", 110), [4]float64{}},
		{"跳过唯一结果行", grouped.Limit(1).Offset(1), [4]float64{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for index, aggregate := range []func(string) (float64, error){tc.query.Sum, tc.query.Avg, tc.query.Min, tc.query.Max} {
				got, err := aggregate("amount")
				if err != nil || got != tc.want[index] {
					t.Errorf("%s 得到 %v，期望 %v，错误 %v", [...]string{"SUM", "AVG", "MIN", "MAX"}[index], got, tc.want[index], err)
				}
			}
		})
	}

	// 统计终端复用同一查询时，分组行及分组总数仍按调用方的链返回。
	count, err := grouped.Count()
	if err != nil || count != 2 {
		t.Fatalf("分组总数为 %d，错误 %v", count, err)
	}
	rows, err := grouped.Field("category").Order("category DESC").Select()
	if err != nil || len(rows) != 2 || rows[0]["category"] != "b" || rows[1]["category"] != "a" {
		t.Fatalf("原分组查询已改变：%v，%v", rows, err)
	}
}

// 严格 SQL 方言不能对唯一聚合结果按已移除的分组字段排序。
func TestGroupedScalarAggregateDropsGroupOrdering(t *testing.T) {
	var statement string
	database := newCursorProjectionTestDB(t, &builder.Pgsql{}, func(query string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
		statement = strings.ToUpper(query)
		return []string{"tp_aggregate"}, [][]driver.Value{{int64(7)}}, nil
	})
	got, err := database.Table("sales").Group("category").Order("category DESC").Sum("amount")
	if err != nil || got != 7 || !strings.Contains(statement, "SUM(") || strings.Contains(statement, "GROUP BY") || strings.Contains(statement, "ORDER BY") {
		t.Fatalf("标量查询包含不适用的子句：%q，结果 %v，错误 %v", statement, got, err)
	}
}
