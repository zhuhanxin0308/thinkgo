//go:build windows

package driver

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestFileCacheWindowsLongPath(t *testing.T) {
	const child = "THINKGO_TEST_CACHE_WINDOWS_LONG_PATH"
	if os.Getenv(child) == "" {
		// 兼容模式只作用于当前子进程。以实际 API 对照确定宿主是否提供传统长度限制。
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestFileCacheWindowsLongPath$", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1", "__COMPAT_LAYER=Win8RTM")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("长路径子进程失败: %v\n%s", err, out)
		}
		t.Logf("%s", out)
		return
	}
	base := t.TempDir()
	// 根目录本身仍在传统上限内，按键生成的文件名才会超过上限。
	const rootLength = windows.MAX_PATH - 14
	baseUnits, err := windows.UTF16FromString(base)
	if err != nil {
		t.Fatal(err)
	}
	padding := rootLength - len(baseUnits)
	if padding < 1 {
		t.Fatalf("临时目录过长，无法构造短根目录对照: %q", base)
	}
	dir := filepath.Join(base, strings.Repeat("d", padding))
	store, err := NewFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	const key, owner = "orders", "worker"
	path := store.lockFilePath(key)
	units, err := windows.UTF16FromString(path)
	if err != nil || len(units) <= windows.MAX_PATH || strings.HasPrefix(path, `\\?\`) {
		t.Fatalf("锁路径没有触及普通 Win32 路径上限: %q (%d) %v", path, len(units), err)
	}
	control, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatalf("相同锁路径的 os.OpenFile 对照失败: %v", err)
	}
	if err := control.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, rawErr := windows.CreateFile(raw, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if rawErr == nil {
		if err := windows.CloseHandle(handle); err != nil {
			t.Fatal(err)
		}
		t.Log("本进程的 CreateFileW 可直接读取长路径，仅验证长路径功能")
	} else {
		t.Logf("本进程的 CreateFileW 无法直接读取相同长路径，os.OpenFile 成功: %v", rawErr)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.AcquireLock(key, owner, time.Minute); err != nil || !ok {
		t.Fatalf("获取长路径租约失败: %t %v", ok, err)
	}
	if ok, err := store.RenewLock(key, owner, time.Hour); err != nil || !ok {
		t.Fatalf("续租长路径租约失败: %t %v", ok, err)
	}
	if ok, err := store.ReleaseLock(key, owner); err != nil || !ok {
		t.Fatalf("释放长路径租约失败: %t %v", ok, err)
	}
	const nextOwner = "next-worker"
	if ok, err := store.AcquireLock(key, nextOwner, time.Minute); err != nil || !ok {
		t.Fatalf("接管已释放的长路径租约失败: %t %v", ok, err)
	}
	if ok, err := store.ReleaseLock(key, owner); err != nil || ok {
		t.Fatalf("旧所有者释放了接管后的长路径租约: %t %v", ok, err)
	}
	for _, value := range []string{"first", "replaced"} {
		if err := store.Set(key, value, 0); err != nil {
			t.Fatal(err)
		}
		if got, found, err := store.Get(key); err != nil || !found || got != value {
			t.Fatalf("长路径缓存读回失败: got=%v found=%t err=%v", got, found, err)
		}
	}
	if err := store.Delete(key); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.Get(key); err != nil || found {
		t.Fatalf("长路径缓存删除后仍可见: %t %v", found, err)
	}
	if err := store.Set(key, "cleanup", 0); err != nil {
		t.Fatal(err)
	}
	if err := store.Clear(); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.Get(key); err != nil || found {
		t.Fatalf("清理目录没有删除已确认身份的长路径缓存项: %t %v", found, err)
	}
}
