package neo4j

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
	"github.com/zhuhanxin0308/thinkgo/v3/db"
)

func TestNeoProjectedRecordShapeAndNull(t *testing.T) {
	const fields = "id,at,status"
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	location := time.FixedZone("工作时区", 8*60*60)
	valid := &neo4j.Record{Keys: []string{"id", "at", "status"}, Values: []any{int64(7), now, nil}}
	executor := &fakeNeo4jExecutor{collectRecords: []*neo4j.Record{valid}}
	connection := &Neo4jConnection{executor: executor}
	connection.SetLocation(location)
	request := newSelectRequest("orders", fields, newPredicate(), "id", "", 0, 0, nil)
	rows, err := connection.Select(t.Context(), request)
	if err != nil || len(rows) != 1 || rows[0]["id"] != int64(7) {
		t.Fatalf("多列投影失败：%v / %v", rows, err)
	}
	if status, found := rows[0]["status"]; !found || status != nil || rows[0]["at"].(time.Time).Location() != location {
		t.Fatalf("投影丢失空列或时区：%v", rows)
	}
	for _, bad := range []*neo4j.Record{
		{Keys: []string{"x"}, Values: []any{nil, "extra"}},
		{Keys: []string{"x", "x"}, Values: []any{nil, 1}},
		{Keys: []string{"x", "y"}, Values: []any{nil}}, nil,
	} {
		executor.collectRecords = []*neo4j.Record{valid, bad}
		rows, err := connection.Select(t.Context(), request)
		if !errors.Is(err, ErrInvalidDatabaseRow) || rows != nil {
			t.Fatalf("异常列形状应令整次查询失败：%v / %v", rows, err)
		}
	}
}

type generatedNeoRows struct {
	neo4j.ResultWithContext
	count int
	row   *neo4j.Record
	read  int
	err   error
}

func (r *generatedNeoRows) NextRecord(ctx context.Context, out **neo4j.Record) bool {
	if err := ctx.Err(); err != nil {
		r.err = err
		return false
	}
	if r.read >= r.count {
		return false
	}
	*out = r.row
	r.read++
	return true
}

func (r *generatedNeoRows) Err() error { return r.err }

func (r *generatedNeoRows) Collect(context.Context) ([]*neo4j.Record, error) {
	return nil, errors.New("超预算前要求逐条消费游标")
}

func TestNeoManagedReadEnforcesMaterializationLimit(t *testing.T) {
	const supportedRows = 100000
	for _, fields := range []string{"id", "*"} {
		record := &neo4j.Record{Keys: []string{"id"}, Values: []any{int64(1)}}
		if fields == "*" {
			record = &neo4j.Record{Keys: []string{"n"}, Values: []any{neo4j.Node{Props: map[string]any{"id": 1}}}}
		}
		rows := &generatedNeoRows{count: supportedRows + 7, row: record}
		session := &managedExecutorSession{result: rows}
		connection := &Neo4jConnection{Driver: &managedExecutorDriver{session: session}}
		request := newSelectRequest("orders", fields, newPredicate(), "id", "", 0, 0, nil)
		got, err := connection.Select(t.Context(), request)
		if !errors.Is(err, db.ErrQueryResultTooMany) || got != nil || rows.read != supportedRows+1 || session.closeCalls != 1 {
			t.Fatalf("超预算查询应在探测行处停止并关闭会话：read=%d close=%d err=%v", rows.read, session.closeCalls, err)
		}
	}
}

func TestNeoBoundedCursorPreservesResultsAndErrors(t *testing.T) {
	const limit = 2
	backendErr := errors.New("游标读取中断")
	record := &neo4j.Record{Values: []any{int64(7)}}
	for _, test := range []struct {
		count    int
		finalErr error
		wantErr  error
	}{{0, nil, nil}, {1, nil, nil}, {limit, nil, nil}, {limit + 2, nil, db.ErrQueryResultTooMany}, {1, backendErr, backendErr}} {
		cursor := &generatedNeoRows{row: record, count: test.count, err: test.finalErr}
		got, err := collectNeo4jRecords(t.Context(), cursor, limit)
		if !errors.Is(err, test.wantErr) || err != nil && got != nil {
			t.Fatalf("读取 %d 行时应保留错误身份并丢弃部分结果：%v / %v", test.count, got, err)
		}
		if err == nil && (len(got) != test.count || len(got) > 0 && got[len(got)-1] != record) {
			t.Fatalf("预算内应返回原始记录：%v", got)
		}
		if cursor.read > limit+1 {
			t.Fatal("游标在首条超额记录后继续读取")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	session := &managedExecutorSession{result: &generatedNeoRows{row: record, count: 1}, closeErr: backendErr}
	executor := &neo4jDriverExecutor{driver: &managedExecutorDriver{session: session}}
	got, err := executor.Collect(ctx, neo4j.AccessModeRead, "RETURN 7", nil)
	if got != nil || !errors.Is(err, context.Canceled) || !errors.Is(err, backendErr) || session.closeCalls != 1 {
		t.Fatalf("取消和关闭错误应一起返回：%v / %v", got, err)
	}
}

func BenchmarkNeoProjectionWidth(b *testing.B) {
	const rowCount = 32
	for _, width := range []int{8, 32, 128, 256} {
		b.Run(strconv.Itoa(width), func(b *testing.B) {
			record := &neo4j.Record{Keys: make([]string, width), Values: make([]any, width)}
			for i := range width {
				record.Keys[i], record.Values[i] = "field"+strconv.Itoa(i), int64(i)
			}
			executor := &fakeNeo4jExecutor{collectRecords: make([]*neo4j.Record, rowCount)}
			for i := range rowCount {
				executor.collectRecords[i] = record
			}
			connection := &Neo4jConnection{executor: executor}
			request := newSelectRequest("orders", strings.Join(record.Keys, ","), newPredicate(), "id", "", 0, 0, nil)
			b.ReportAllocs()
			for b.Loop() {
				executor.calls = executor.calls[:0]
				rows, err := connection.Select(b.Context(), request)
				if err != nil || len(rows) != rowCount || len(rows[0]) != width {
					b.Fatal("投影装配失败", err)
				}
			}
		})
	}
}
