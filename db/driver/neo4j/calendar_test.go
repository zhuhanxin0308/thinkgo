package neo4j

import (
	"errors"
	"testing"
	"time"
)

func TestCalendarTransport(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	if needsCalendarTransport(time.UTC) || needsCalendarTransport(time.FixedZone("fixed", 8*60*60)) || !needsCalendarTransport(ny) {
		t.Fatal("进程时区风险判断错误")
	}
	civil := time.Date(2026, time.March, 8, 2, 30, 0, 123456789, time.UTC)
	field := map[string]any{"civil": civil}
	list := map[string]any{"civil": []any{civil}}
	app := time.FixedZone("app", 8*60*60)
	row, err := decodeCalendarRow([]any{[]any{"at", field}, []any{"other", civil}, []any{"many", list}, []any{"nil", nil}}, app)
	if err != nil || row["at"] != time.Date(2026, time.March, 8, 2, 30, 0, 123456789, app) || row["other"] != civil.In(app) || row["many"].([]any)[0] != row["at"] || row["nil"] != nil || len(row) != 4 {
		t.Fatalf("日历值或时刻转换错误: %#v %v", row, err)
	}
	for _, bad := range []any{nil, []any{nil}, []any{[]any{nil, 1}}, []any{[]any{"at", 1}, []any{"at", 2}}, []any{[]any{"at", field}}, []any{[]any{"at", list}}, []any{[]any{"at", map[string]any{"civil": 12}}}, []any{[]any{"at", map[string]any{"civil": []any{"bad"}}}}} {
		if _, err := decodeCalendarRow(bad, ny); !errors.Is(err, ErrInvalidDatabaseRow) {
			t.Fatalf("应拒绝错误或落入应用时区空档的值: %#v %v", bad, err)
		}
	}
}
