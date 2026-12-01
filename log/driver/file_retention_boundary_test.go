package driver

import (
	"errors"
	"math"
	"os"
	"strconv"
	"testing"
	"time"
)

// 保留期按应用日历计算；极大正数不能反向清理近期文件。
func TestFileRetentionUsesCalendarAgeWithoutOverflow(t *testing.T) {
	location, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, now := range []time.Time{
		time.Date(2024, 3, 1, 12, 0, 0, 0, location),
		time.Date(2024, 11, 4, 12, 0, 0, 0, location),
	} {
		for _, days := range []int{1, 2, math.MaxInt} {
			dir := t.TempDir()
			yesterday := writeTestLogFile(t, dir, now.AddDate(0, 0, -1), "", 1)
			older := writeTestLogFile(t, dir, now.AddDate(0, 0, -2), "", 1)
			file, err := NewFileWithOptions(dir, FileOptions{RetentionDays: days})
			if err != nil {
				t.Fatal(err)
			}
			if err := file.cleanupLocked(now); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(yesterday); err != nil {
				t.Errorf("%d 天保留期误删前一日文件: %v", days, err)
			}
			_, err = os.Stat(older)
			if days == 1 && !errors.Is(err, os.ErrNotExist) || days >= 2 && err != nil {
				t.Errorf("%d 天保留期与日历年龄不一致: %v", days, err)
			}
		}
	}
}

// 只在确实无法满足配额时复核忙文件；治理期间刚释放的最老文件可在本次回收。
func TestFileCapacityVisitsBusyCandidatesAtMostTwice(t *testing.T) {
	const busy, idle = 6, 18
	dir := t.TempDir()
	now := time.Now().UTC()
	probe := writeTestLogFile(t, dir, now, "", 10)
	info, err := os.Stat(probe)
	if err != nil {
		t.Fatal(err)
	}
	files := make([]managedLogFile, busy+idle)
	visits := map[string]int{}
	for index := range files {
		files[index] = managedLogFile{path: strconv.Itoa(index), name: strconv.Itoa(index), date: now, info: info}
	}
	file := newFile(dir, FileOptions{RetentionDays: 1, MaxFiles: busy - 1, MaxTotalSize: (busy - 1) * info.Size()})
	err = file.enforceRetention(files, now, func(candidate managedLogFile) (bool, error) {
		visits[candidate.name]++
		index, _ := strconv.Atoi(candidate.name)
		return index >= busy || index == 0 && visits[candidate.name] == 2, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for index := range files {
		want := 1
		if index == 0 {
			want = 2
		}
		if got := visits[files[index].name]; got != want {
			t.Errorf("候选 %d 尝试 %d 次，期望 %d 次", index, got, want)
		}
	}
}
