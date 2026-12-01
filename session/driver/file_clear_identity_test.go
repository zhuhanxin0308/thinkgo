package driver

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type unreadableSessionTempInfo struct{ os.DirEntry }

func (unreadableSessionTempInfo) Info() (os.FileInfo, error) { return nil, fs.ErrPermission }

// TestSessionClearChecksCurrentTemporaryAge 验证目录枚举后开始的新写入拥有自己的临时文件保留期。
func TestSessionClearChecksCurrentTemporaryAge(t *testing.T) {
	store, dir := newTestFileDriver(t)
	path := filepath.Join(dir, ".tmp-session-login")
	now := time.Now().Truncate(time.Second)
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, now, now.Add(-fileSessionTempMaxAge)); err != nil {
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
		t.Fatalf("新会话临时文件被提前清理: %q %v", got, err)
	}
	noInfo := []os.DirEntry{unreadableSessionTempInfo{entries[0]}}
	if err := store.clearEntries(noInfo, now.Add(fileSessionTempMaxAge)); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("会话目录枚举的权限错误被丢弃: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("未能确认枚举资格却删除了会话临时文件: %v", err)
	}
	if err := store.clearEntries(entries, now.Add(fileSessionTempMaxAge)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("达到清理时限的临时文件仍存在: %v", err)
	}
}
