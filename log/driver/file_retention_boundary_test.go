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

func TestFileTotalSizeReclaimsIdleSegmentAfterSameFileBatch(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	entry := &log.LogEntry{Time: now, Level: "info", Message: "累计容量"}
	line := entry.FormatEntry() + "\n"
	const linesAtLimit = 4
	old := writeTestLogFile(t, dir, now.AddDate(0, 0, -1), "", 2*len(line))
	file, err := NewFileWithOptions(dir, FileOptions{MaxTotalSize: int64(linesAtLimit * len(line))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	for range 2 {
		if err := file.WriteEntry(entry); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(old); err != nil {
		t.Fatalf("目录恰好达到总额时应保留旧段: %v", err)
	}
	if err := file.SaveEntries([]*log.LogEntry{entry, entry}); err != nil {
		t.Fatalf("回收旧段足以容纳完整批次: %v", err)
	}
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("目录合计超额后应立即回收旧段: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, now.Format(time.DateOnly)+".log"))
	if err != nil || string(data) != strings.Repeat(line, linesAtLimit) {
		t.Fatalf("应保留活动段完整批次，实际 %q，错误 %v", data, err)
	}
}

func TestFileTotalSizeAccountsForPeerAppendsToAnotherDate(t *testing.T) {
	t.Run("顺序追加", func(t *testing.T) { checkPeerAppends(t, false) })
	t.Run("并发追加", func(t *testing.T) { checkPeerAppends(t, true) })
}

func checkPeerAppends(t *testing.T, concurrent bool) {
	t.Helper()
	dir := t.TempDir()
	fresh := sharedLogWrite{Time: time.Now().UTC(), Message: "跨进程追加"}
	old := fresh
	old.Time = old.Time.AddDate(0, 0, -1)
	line := fresh.entry().FormatEntry() + "\n"
	const linesAtLimit = 3
	options := FileOptions{MaxTotalSize: int64(linesAtLimit * len(line))}
	file, err := NewFileWithOptions(dir, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	if err := fresh.appendTo(file); err != nil {
		t.Fatal(err)
	}
	peer := startSharedLogPeer(t, dir, options)
	if concurrent {
		if message := peer.write(t, old); message != "" {
			t.Fatal(message)
		}
		// 两个进程各追加一条。目录锁内先写的进程恰好达到上限，后写的进程必须报告容量错误。
		localResult := make(chan error, 1)
		go func() { localResult <- fresh.appendTo(file) }()
		peerMessage := peer.write(t, old)
		localErr := <-localResult
		if (localErr == nil) == (peerMessage == "") {
			t.Fatalf("应有且仅有一次写入报告超额，本进程 %v，子进程 %q", localErr, peerMessage)
		}
		message := peerMessage
		if localErr != nil {
			message = localErr.Error()
		}
		if !strings.Contains(message, "当前日志总容量") || !strings.Contains(message, "无可清理文件") {
			t.Fatalf("两段均在使用时应明确报告容量错误: %s", message)
		}
	} else {
		for range 2 {
			if message := peer.write(t, old); message != "" {
				t.Fatal(message)
			}
		}
		if err := fresh.appendTo(file); err == nil || !strings.Contains(err.Error(), "无可清理文件") {
			t.Fatalf("两个活动段合计超额时应报告清理失败: %v", err)
		}
	}
	oldPath := filepath.Join(dir, old.Time.Format(time.DateOnly)+".log")
	freshPath := filepath.Join(dir, fresh.Time.Format(time.DateOnly)+".log")
	for name, want := range map[string]string{oldPath: old.entry().FormatEntry() + "\n", freshPath: line} {
		data, err := os.ReadFile(name)
		if err != nil || string(data) != strings.Repeat(want, 2) {
			t.Fatalf("活动段 %s 中应保留两条完整记录，实际 %q，错误 %v", name, data, err)
		}
	}
	peer.kill(t)
	if err := fresh.appendTo(file); err != nil {
		t.Fatalf("另一个活动段已释放后应重试并恢复写入: %v", err)
	}
	if _, err := os.Stat(oldPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("进程退出后应回收旧段: %v", err)
	}
	data, err := os.ReadFile(freshPath)
	if err != nil || string(data) != strings.Repeat(line, linesAtLimit) {
		t.Fatalf("恢复后应保留全部三条当前日志，实际 %q，错误 %v", data, err)
	}
}

func TestFileTotalSizeIncludesSegmentsBeyondFirstDirectoryRead(t *testing.T) {
	const oldSegments = 80
	dir := t.TempDir()
	now := time.Now().UTC()
	old := now.AddDate(0, 0, -1)
	for index := 1; index <= oldSegments; index++ {
		writeTestLogFile(t, dir, old, "_"+strconv.Itoa(index), 1)
	}
	entry := &log.LogEntry{Time: now, Level: "info", Message: "目录分页"}
	lineSize := len(entry.FormatEntry()) + 1
	// 第二次追加使总额恰好超过一字节，必须遍历足够多的段才会发现。
	file, err := NewFileWithOptions(dir, FileOptions{MaxTotalSize: int64(2*lineSize + oldSegments - 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	for range 2 {
		if err := file.WriteEntry(entry); err != nil {
			t.Fatal(err)
		}
	}
	files, err := file.managedLogFilesLocked(time.UTC)
	if err != nil || len(files) != oldSegments {
		t.Fatalf("应只回收一个占用一字节的旧段，剩余 %d 个文件，错误 %v", len(files), err)
	}
}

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
