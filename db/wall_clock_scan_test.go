package db_test

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
)

// SQLite 提供真实的 SQL 游标与 TIMESTAMP 列元数据，框架使用 PostgreSQL 的墙上时间策略。
func TestPostgresWallClockScanThroughSQLRows(t *testing.T) {
	raw, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	database := db.NewDB(db.NewSQLConnection(raw, &builder.Pgsql{}))
	t.Cleanup(func() { _ = database.Close() })
	if err := raw.Ping(); err != nil {
		if strings.Contains(err.Error(), "requires cgo") || strings.Contains(err.Error(), "CGO_ENABLED=0") {
			t.Skipf("SQLite 游标测试需要 CGO: %v", err)
		}
		t.Fatal(err)
	}
	checkWallClockSQLReads(t, database, "clock_events")
	if active := raw.Stats().InUse; active != 0 {
		t.Errorf("扫描错误返回后仍有 %d 个活跃 SQL 连接", active)
	}
}

// 相同查询同时用于本地 SQL 游标与真实 PostgreSQL 集成，逐项核验字段、回调与错误分类。
func checkWallClockSQLReads(t *testing.T, database *db.DB, table string) {
	t.Helper()
	location, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	database.SetLocation(location)
	if _, err := database.Execute("CREATE TABLE " + table + " (id INTEGER PRIMARY KEY, event_at TIMESTAMP, business_day DATE)"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := database.Execute("DROP TABLE " + table); err != nil {
			t.Error(err)
		}
	})
	const fraction = 123456000
	values := []string{"2026-03-08 01:30:00.123456", "2026-03-08 02:30:00.123456", "2026-03-08 03:30:00.123456", "2026-11-01 01:30:00.123456"}
	for index, value := range values {
		if _, err := database.Execute("INSERT INTO "+table+" (id, event_at) VALUES (?, ?)", index+1, value); err != nil {
			t.Fatal(err)
		}
	}
	all := database.Table(table).WithContext(t.Context()).Order("id ASC")
	gap := all.Where("id", 2)
	if _, err := gap.Select(); !errors.Is(err, db.ErrInvalidDatabaseRow) {
		t.Errorf("不能将空档行作为另一个合法时刻交付: %v", err)
	}
	var calls int
	err = all.Each(func(map[string]any) bool { calls++; return true })
	if !errors.Is(err, db.ErrInvalidDatabaseRow) || calls != 1 {
		t.Errorf("游标应只交付空档前的一行: calls=%d err=%v", calls, err)
	}
	calls = 0
	if err := all.Each(func(map[string]any) bool { calls++; return false }); err != nil || calls != 1 {
		t.Errorf("调用方停止后不应扫描后续空档行: calls=%d err=%v", calls, err)
	}
	for _, fields := range [][]string{{"event_at"}, {"event_at", "id"}, {"id", "event_at"}} {
		if _, err := gap.Column(fields[0], fields[1:]...); !errors.Is(err, db.ErrInvalidDatabaseRow) {
			t.Errorf("Column %v 应报告无法表示的值或键: %v", fields, err)
		}
	}
	if _, err := gap.Column("id"); err != nil {
		t.Fatalf("只读取有效列不应受其它列影响: %v", err)
	}
	for id, want := range map[int]time.Time{
		1: time.Date(2026, time.March, 8, 1, 30, 0, fraction, location),
		3: time.Date(2026, time.March, 8, 3, 30, 0, fraction, location),
		4: time.Date(2026, time.November, 1, 1, 30, 0, fraction, location),
	} {
		value, err := all.Where("id", id).Value("event_at")
		if err != nil || value != want {
			t.Errorf("第 %d 行未保留日历字段、区域或原有重复时段选择: %v / %v", id, value, err)
		}
	}
	database.SetLocation(time.UTC)
	wantUTC := time.Date(2026, time.March, 8, 2, 30, 0, fraction, time.UTC)
	if value, err := gap.Value("event_at"); err != nil || value != wantUTC {
		t.Errorf("UTC 应可无损表示相同的数据库值: %v / %v", value, err)
	}

	t.Run("跳过整日的日期列", func(t *testing.T) {
		apia, err := time.LoadLocation("Pacific/Apia")
		if err != nil {
			t.Fatal(err)
		}
		defer database.SetLocation(database.Location())
		database.SetLocation(apia)
		for index, day := range []string{"2011-12-30", "2011-12-31"} {
			id := index + 1
			if _, err := database.Execute("UPDATE "+table+" SET business_day = ? WHERE id = ?", day, id); err != nil {
				t.Fatal(err)
			}
			value, err := all.Where("id", id).Value("business_day")
			if index == 0 {
				if !errors.Is(err, db.ErrInvalidDatabaseRow) {
					t.Errorf("不存在的日期应返回非法行错误: %v / %v", value, err)
				}
			} else if err != nil || value != time.Date(2011, time.December, 31, 0, 0, 0, 0, apia) {
				t.Errorf("相邻合法日期读取错误: %v / %v", value, err)
			}
		}
	})
}
