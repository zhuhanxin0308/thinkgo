package neo4j

import (
	"errors"
	"testing"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
	"github.com/zhuhanxin0308/thinkgo/v3/db"
)

// 通过公开查询消费驱动记录，覆盖投影、节点、嵌套内容和会话释放。
func TestNeoWallClockAcrossReadShapes(t *testing.T) {
	location, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	gap := time.Date(2026, time.March, 8, 2, 30, 0, 123456789, time.UTC)
	fold := time.Date(2026, time.November, 1, 1, 30, 0, 123456789, time.UTC)
	for _, tc := range []struct {
		name   string
		fields string
		value  any
	}{
		{"投影", "at", neo4j.LocalDateTime(gap)},
		{"节点", "*", neo4j.Node{Props: map[string]any{"at": neo4j.LocalDateTime(gap)}}},
		{"嵌套", "at", []any{gap, map[string]any{"times": []any{neo4j.LocalDateTime(gap)}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := &managedExecutorSession{result: &managedExecutorResult{records: []*neo4j.Record{
				{Keys: []string{"at"}, Values: []any{tc.value}},
			}}}
			conn := &Neo4jConnection{Driver: &managedExecutorDriver{session: session}}
			database := db.NewDB(conn)
			database.SetLocation(location)
			rows, err := database.Table("events").Field(tc.fields).Select()
			if !errors.Is(err, db.ErrInvalidDatabaseRow) || rows != nil || session.closeCalls != 1 {
				t.Fatalf("节点转换失败应释放会话并报告非法行: rows=%v err=%v close=%d", rows, err, session.closeCalls)
			}
		})
	}
	executor := &fakeNeo4jExecutor{collectRecords: []*neo4j.Record{
		{Keys: []string{"local", "instant"}, Values: []any{neo4j.LocalDateTime(fold), gap}},
	}}
	connection := &Neo4jConnection{executor: executor}
	database := db.NewDB(connection)
	database.SetLocation(location)
	rows, err := database.Table("events").Field("local,instant").Select()
	wantFold := time.Date(2026, time.November, 1, 1, 30, 0, fold.Nanosecond(), location)
	if err != nil || len(rows) != 1 || rows[0]["local"] != wantFold || rows[0]["instant"] != gap.In(location) {
		t.Fatalf("重复时段与绝对时刻应保持原有区别: %v, %v", rows, err)
	}
}
