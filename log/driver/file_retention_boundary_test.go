package driver

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/log"
)

func TestFileActiveSegmentOverTotalSizeDuringCleanupInterval(t *testing.T) {
	for _, test := range []struct {
		name    string
		records int
		append  func(*File, *log.LogEntry) error
	}{
		{"单条追加", 1, (*File).WriteEntry},
		{"批量追加", 2, func(driver *File, entry *log.LogEntry) error {
			return driver.SaveEntries([]*log.LogEntry{entry, entry})
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			now := time.Now().UTC()
			entry := &log.LogEntry{Time: now, Level: "info", Message: "同段追加"}
			line := entry.FormatEntry() + "\n"
			const linesAtLimit = 2
			driver, err := NewFileWithOptions(dir, FileOptions{MaxTotalSize: int64(linesAtLimit * len(line))})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = driver.Close() })
			if err := driver.WriteEntry(entry); err != nil {
				t.Fatal(err)
			}
			// 零字节过期段不占容量，可观察本次追加是否提前执行了周期清理。
			expired := writeTestLogFile(t, dir, now.AddDate(0, 0, -DefaultRetentionDays-1), "", 0)
			if err := driver.WriteEntry(entry); err != nil {
				t.Fatalf("恰好达到上限时应成功: %v", err)
			}
			if _, err := os.Stat(expired); err != nil {
				t.Fatalf("达到上限仍应保留周期清理节流: %v", err)
			}
			if err := test.append(driver, entry); err == nil || !strings.Contains(err.Error(), "无可清理文件") {
				t.Fatalf("活动段已超过整个目录上限，应在清理后报告容量错误: %v", err)
			}
			if _, err := os.Stat(expired); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("清理应回收过期空闲段: %v", err)
			}
			active := filepath.Join(dir, now.Format(time.DateOnly)+".log")
			content, err := os.ReadFile(active)
			if err != nil || string(content) != strings.Repeat(line, linesAtLimit+test.records) {
				t.Fatalf("容量错误返回时活动段应保留全部完整记录: %q, %v", content, err)
			}
			next := *entry
			next.Time = now.AddDate(0, 0, 1)
			if err := driver.WriteEntry(&next); err != nil {
				t.Fatalf("切换日期并释放超限旧段后应恢复写入: %v", err)
			}
			if _, err := os.Stat(active); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("已释放的超限旧段应被回收: %v", err)
			}
		})
	}
}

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
