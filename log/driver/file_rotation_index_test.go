package driver

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 每个连续满段在单次目录锁内只需探测一次；容量较小的新记录仍可复用更早的空隙。
func TestBatchRotationSelectsEarliestFitWithBoundedProbes(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	const full, limit = 64, 100
	file := NewFile(dir, limit)
	for index := range full {
		suffix := ""
		if index != 0 {
			suffix = fmt.Sprintf("_%d", index)
		}
		size := limit
		if index == 1 {
			size -= 3
		}
		writeTestLogFile(t, dir, now, suffix, size)
	}
	var index segmentCapacityIndex
	probes := 0
	stat := func(path string) (os.FileInfo, error) { probes++; return os.Stat(path) }
	date := now.Format(time.DateOnly)
	for offset := range full {
		name, segment, err := file.selectFileSegment(date, 8, &index, stat)
		if err != nil || segment != full+offset || filepath.Base(name) != fmt.Sprintf("%s_%d.log", date, full+offset) {
			t.Fatalf("连续轮转选段不符，偏移 %d，段 %d，文件 %q，错误 %v", offset, segment, name, err)
		}
		index.set(segment, 0)
	}
	name, segment, err := file.selectFileSegment(date, 3, &index, stat)
	if err != nil || segment != 1 || filepath.Base(name) != date+"_1.log" || probes != 2*full {
		t.Fatalf("较小记录不能复用更早的段，或重复探测了文件：%q，段 %d，探测 %d，错误 %v", name, segment, probes, err)
	}
	// 下次进入目录锁必须重新观察已删除的早期段。
	if err := os.Remove(filepath.Join(dir, date+".log")); err != nil {
		t.Fatal(err)
	}
	name, segment, err = file.selectFileSegment(date, 8, &segmentCapacityIndex{}, os.Stat)
	if err != nil || segment != 0 || filepath.Base(name) != date+".log" {
		t.Fatalf("新批次忽略了最早空洞: %q，段 %d，错误 %v", name, segment, err)
	}
}

func BenchmarkBatchRotationSegmentLookup(b *testing.B) {
	dir := b.TempDir()
	now := time.Now().UTC()
	const segments = 128
	file := NewFile(dir, 8)
	for index := range segments {
		name := now.Format(time.DateOnly)
		if index > 0 {
			name += fmt.Sprintf("_%d", index)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".log"), []byte("已写满段"), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	fullInfo, err := os.Stat(filepath.Join(dir, now.Format(time.DateOnly)+".log"))
	if err != nil {
		b.Fatal(err)
	}
	for _, cached := range []bool{false, true} {
		b.Run(fmt.Sprintf("索引=%t", cached), func(b *testing.B) {
			b.ReportAllocs()
			date := now.Format(time.DateOnly)
			for b.Loop() {
				newSegments := make(map[string]bool, segments)
				stat := func(path string) (os.FileInfo, error) {
					if newSegments[path] {
						return fullInfo, nil
					}
					return os.Stat(path)
				}
				var index *segmentCapacityIndex
				if cached {
					index = &segmentCapacityIndex{}
				}
				for range segments {
					name, segment, err := file.selectFileSegment(date, 4, index, stat)
					if err != nil {
						b.Fatal(err)
					}
					newSegments[name] = true
					if index != nil {
						index.set(segment, 0)
					}
				}
			}
		})
	}
}
