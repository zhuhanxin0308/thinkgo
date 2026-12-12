package driver

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/winfile"
)

type unreadableCacheTempInfo struct{ os.DirEntry }

func (unreadableCacheTempInfo) Info() (os.FileInfo, error) { return nil, fs.ErrPermission }

// TestFileCacheClearChecksCurrentTemporaryAge 模拟目录枚举后，同名临时文件已被新一轮缓存写入替换。
func TestFileCacheClearChecksCurrentTemporaryAge(t *testing.T) {
	store, dir := newTestFileDriver(t)
	path := filepath.Join(dir, ".tmp-cache-report")
	now := time.Now().Truncate(time.Second)
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, now, now.Add(-staleTempFileAge)); err != nil {
		t.Fatal(err)
	}
	old, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	entries := []os.DirEntry{fs.FileInfoToDirEntry(old)}
	if err := os.Rename(path, path+".previous"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, now, now); err != nil {
		t.Fatal(err)
	}
	if err := store.clearEntries(entries, now); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "new" {
		t.Fatalf("新缓存临时文件被提前清理: %q %v", got, err)
	}
	noInfo := []os.DirEntry{unreadableCacheTempInfo{entries[0]}}
	if err := store.clearEntries(noInfo, now.Add(staleTempFileAge)); err != nil {
		t.Fatalf("无法取得枚举属性的缓存临时文件应被跳过: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("未能确认枚举资格却删除了缓存临时文件: %v", err)
	}
	// 枚举后目录若被普通文件替换，已经符合年龄条件的项仍须报告真实的身份读取错误。
	changedDir := &File{path: path}
	_, lookupErr := winfile.LstatIdentity(filepath.Join(path, old.Name()))
	var pathErr *os.PathError
	if !errors.As(lookupErr, &pathErr) {
		t.Fatalf("普通文件不应包含临时文件: %v", lookupErr)
	}
	wantErr := pathErr.Err
	if errors.Is(wantErr, os.ErrNotExist) {
		wantErr = nil
	}
	if got := changedDir.clearEntries(entries, now); !errors.Is(got, wantErr) {
		t.Fatalf("已选中缓存项的身份读取错误不符: got=%v lookup=%v", got, lookupErr)
	}
	if err := store.clearEntries(entries, now.Add(staleTempFileAge)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("达到清理时限的临时文件仍存在: %v", err)
	}
}

// TestClearObservedCacheEntryKeepsLaterWrite 验证清理普通记录的授权不能转给同路径的后续提交。
func TestClearObservedCacheEntryKeepsLaterWrite(t *testing.T) {
	for _, initiallyPresent := range []bool{false, true} {
		store, _ := newTestFileDriver(t)
		const key = "report:total"
		path := store.cacheFilePath(key)
		if initiallyPresent {
			if err := store.Set(key, "old", 0); err != nil {
				t.Fatal(err)
			}
		}
		data, identity, found, err := store.readManagedFile(path, maxFileCacheEntryBytes)
		if err != nil || found != initiallyPresent {
			t.Fatalf("读取清理快照失败: found=%t err=%v", found, err)
		}
		if err := store.Set(key, "new", 0); err != nil {
			t.Fatal(err)
		}
		if err := clearObservedCacheEntry(path, data, identity, found); err != nil {
			t.Fatal(err)
		}
		if got, found, err := store.Get(key); err != nil || !found || got != "new" {
			t.Errorf("旧快照误删新提交: 原来存在=%t 新值=%v found=%t err=%v", initiallyPresent, got, found, err)
		}
	}
}
