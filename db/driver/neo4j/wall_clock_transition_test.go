package neo4j

import (
	"errors"
	"testing"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
)

// 业务时区的跳变可能只跳过半小时，也可能跳过整个日期。
func TestNeo4jReadsHalfHourGapAndSkippedDate(t *testing.T) {
	for _, test := range []struct {
		zone  string
		wall  time.Time
		valid bool
		date  bool
	}{
		{"Australia/Lord_Howe", time.Date(2026, 10, 4, 2, 15, 0, 123456789, time.UTC), false, false},
		{"Australia/Lord_Howe", time.Date(2026, 4, 5, 1, 45, 0, 123456789, time.UTC), true, false},
		{"Pacific/Apia", time.Date(2011, 12, 30, 0, 0, 0, 0, time.UTC), false, true},
		{"Pacific/Apia", time.Date(2011, 12, 31, 0, 0, 0, 0, time.UTC), true, true},
	} {
		t.Run(test.zone+"/"+test.wall.Format(time.DateTime), func(t *testing.T) {
			location, err := time.LoadLocation(test.zone)
			if err != nil {
				t.Fatal(err)
			}
			wall := test.wall
			var value any = neo4j.LocalDateTime(wall)
			if test.date {
				value = neo4j.Date(wall)
			}
			record := &neo4j.Record{Keys: []string{"at", "instant"}, Values: []any{value, wall}}
			connection := &Neo4jConnection{executor: &fakeNeo4jExecutor{collectRecords: []*neo4j.Record{record}}}
			connection.SetLocation(location)
			request := newSelectRequest("events", "at,instant", newPredicate(), "id", "", 0, 0, nil)
			rows, err := connection.Select(t.Context(), request)
			if !test.valid {
				if !errors.Is(err, ErrInvalidDatabaseRow) || rows != nil {
					t.Fatalf("不存在的业务日历值应拒绝整行：%v, %v", rows, err)
				}
				return
			}
			if err != nil || len(rows) != 1 {
				t.Fatalf("合法日历值读取失败：%v, %v", rows, err)
			}
			want := time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), wall.Second(), wall.Nanosecond(), location)
			if rows[0]["at"] != want || rows[0]["instant"] != wall.In(location) {
				t.Fatalf("合法重叠或绝对时刻改变：行=%v，预期墙钟=%v", rows[0], want)
			}
		})
	}
}

// 只有时间的属性沿用驱动的日期锚点，应用时区仅重新解释无偏移的钟面值。
func TestNeo4jLocalTimeKeepsDriverDateAnchor(t *testing.T) {
	location, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	source := time.Date(2026, time.March, 8, 2, 15, 16, 123456789, time.FixedZone("origin", (5*60+30)*60))
	local := neo4j.LocalTimeOf(source)
	offset := neo4j.OffsetTimeOf(source)
	record := &neo4j.Record{Keys: []string{"local", "offset"}, Values: []any{local, offset}}
	connection := &Neo4jConnection{executor: &fakeNeo4jExecutor{collectRecords: []*neo4j.Record{record}}}
	connection.SetLocation(location)
	request := newSelectRequest("events", "local,offset", newPredicate(), "id", "", 0, 0, nil)
	rows, err := connection.Select(t.Context(), request)
	if err != nil || len(rows) != 1 {
		t.Fatalf("无日期的时间读取失败：%v, %v", rows, err)
	}
	year, month, day := time.Time(local).Date()
	want := time.Date(year, month, day, source.Hour(), source.Minute(), source.Second(), source.Nanosecond(), location)
	if rows[0]["local"] != want || rows[0]["offset"] != time.Time(offset).In(location) {
		t.Fatalf("驱动锚点或偏移时间的绝对时刻改变：%v", rows[0])
	}
}
