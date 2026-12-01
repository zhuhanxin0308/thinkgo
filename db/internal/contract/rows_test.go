package contract

import (
	"errors"
	"testing"
	"time"
)

// 时区可能跳过半小时或整个日期，能否表示取决于全部日历字段能否往返。
func TestWallClockTimeRegionalTransitions(t *testing.T) {
	const layout = "2006-01-02 15:04:05.000000000"
	for _, tc := range []struct {
		zone, civil string
		gap         bool
	}{
		{"Australia/Lord_Howe", "2026-10-04 01:59:59.999999999", false},
		{"Australia/Lord_Howe", "2026-10-04 02:15:00.123456789", true},
		{"Australia/Lord_Howe", "2026-10-04 02:30:00.000000001", false},
		{"Pacific/Apia", "2011-12-30 12:00:00.123456789", true},
		{"Pacific/Apia", "2011-12-31 00:00:00.000000001", false},
	} {
		t.Run(tc.zone+"/"+tc.civil, func(t *testing.T) {
			location, err := time.LoadLocation(tc.zone)
			if err != nil {
				t.Fatal(err)
			}
			source, err := time.Parse(layout, tc.civil)
			if err != nil {
				t.Fatal(err)
			}
			got, err := WallClockTime(source, location)
			if tc.gap {
				if !errors.Is(err, ErrInvalidDatabaseRow) || !got.IsZero() {
					t.Fatalf("空档应返回非法行错误: %v, %v", got, err)
				}
				return
			}
			if err != nil || got.Location() != location || got.Format(layout) != tc.civil {
				t.Fatalf("日历字段、纳秒或区域有误: %v, %v", got, err)
			}
		})
	}
}
