package contract

import (
	"errors"
	"fmt"
	"time"
)

// MaxMaterializedRows 是核心和内置驱动消费单次物化结果时共同遵守的行数上限。
const MaxMaterializedRows = 100000

// ErrInvalidDatabaseRow 表示结果列或驱动值不满足行映射约束。
var ErrInvalidDatabaseRow = errors.New("数据库结果行非法")

// WallClockTime 将数据库日历字段绑定到应用时区。跳过的本地时间无法表示，重复时段沿用 time.Date 的选择。
func WallClockTime(value time.Time, location *time.Location) (time.Time, error) {
	year, month, day := value.Date()
	hour, minute, second := value.Clock()
	nanos := value.Nanosecond()
	result := time.Date(year, month, day, hour, minute, second, nanos, location)
	actualYear, actualMonth, actualDay := result.Date()
	actualHour, actualMinute, actualSecond := result.Clock()
	if actualYear != year || actualMonth != month || actualDay != day ||
		actualHour != hour || actualMinute != minute || actualSecond != second || result.Nanosecond() != nanos {
		return time.Time{}, fmt.Errorf("%w: 指定的本地时间在时区 %s 中不存在", ErrInvalidDatabaseRow, location)
	}
	return result, nil
}
