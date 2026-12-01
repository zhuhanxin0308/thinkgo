package contract

import (
	"errors"
	"testing"
	"time"
)

// 跳过整天和半小时的时区变化都应通过日历字段校验，不能假定差值固定为一小时。
func TestWallClockTimeAcrossCivilTransitions(t *testing.T) {
	for _, tc := range []struct {
		zone, civil string
		gap         bool
	}{
		{"Pacific/Apia", "2011-12-30 12:00:00.123456789", true},
		{"Australia/Lord_Howe", "2026-10-04 02:15:00.123456789", true},
		{"Australia/Lord_Howe", "2026-10-04 02:45:00.123456789", false},
		{"America/New_York", "2026-11-01 01:30:00.123456789", false},
	} {
		t.Run(tc.zone+"/"+tc.civil, func(t *testing.T) {
			loc, err := time.LoadLocation(tc.zone)
			if err != nil {
				t.Fatal(err)
			}
			const layout = time.DateTime + ".000000000"
			source, err := time.Parse(layout, tc.civil)
			if err != nil {
				t.Fatal(err)
			}
			result, err := WallClockTime(source, loc)
			if tc.gap {
				if !errors.Is(err, ErrInvalidDatabaseRow) || !result.IsZero() {
					t.Fatalf("无法表示的日历值必须报错：%v，%v", result, err)
				}
			} else if err != nil || result.Format(layout) != tc.civil || result.Location() != loc {
				t.Fatalf("可表示的日历字段、精度和区域必须保留：%v，%v", result, err)
			}
		})
	}
}
