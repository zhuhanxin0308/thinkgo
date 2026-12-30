package apppath

import (
	"path/filepath"
	"testing"
)

func TestStorageResolvesApplicationRuntime(t *testing.T) {
	base := t.TempDir()
	outside := filepath.Join(t.TempDir(), "logs")
	for path, want := range map[string]string{
		".": base, "runtime": base, "runtime/cache": filepath.Join(base, "cache"),
		"session": filepath.Join(base, "session"), outside: outside,
	} {
		if got, err := Storage(base, path); err != nil || got != want {
			t.Fatalf("存储路径 %q 解析为 %q，期望 %q，错误 %v", path, got, want, err)
		}
	}
	for _, path := range []string{"", " cache", "runtime/ cache", "cache ", "bad\npath", "\xff", "../escape", "a/../b", "a\\..\\b"} {
		if _, err := Storage(base, path); err == nil {
			t.Fatalf("不应接受存储路径 %q", path)
		}
	}
}
