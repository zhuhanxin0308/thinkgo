package contract

import (
	"errors"
	"fmt"
	"time"
)

// ErrInvalidDatabaseRow 标记核心和驱动无法按约定映射的数据库结果。
var ErrInvalidDatabaseRow = errors.New("数据库结果行非法")

// MaxMaterializedRows 是核心和内置驱动消费单次物化结果时共同遵守的行数上限。
const MaxMaterializedRows = 100000

// WallClockTime 将无时区日历字段绑定到指定时区。重复时段沿用 time.Date 的选择。
func WallClockTime(value time.Time, location *time.Location) (time.Time, error) {
	year, month, day := value.Date()
	hour, minute, second := value.Clock()
	bound := time.Date(year, month, day, hour, minute, second, value.Nanosecond(), location)
	by, bm, bd := bound.Date()
	bh, bmin, bs := bound.Clock()
	if year != by || month != bm || day != bd || hour != bh || minute != bmin || second != bs {
		return time.Time{}, fmt.Errorf("%w: 时区 %s 不存在本地时间 %s", ErrInvalidDatabaseRow, location, value.Format(time.DateTime))
	}
	return bound, nil
}
