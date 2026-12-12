package winfile

import (
	"os"
	"path/filepath"
	"testing"
)

// TestLstatIdentitySurvivesReplacement 验证按路径取得的身份属于当时的文件，延后比较不会转向替换文件。
func TestLstatIdentitySurvivesReplacement(t *testing.T) {
	dir := t.TempDir()
	path, archived := filepath.Join(dir, "current"), filepath.Join(dir, "previous")
	if err := os.WriteFile(path, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	first, err := LstatIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, archived); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	previous, err := LstatIdentity(archived)
	if err != nil {
		t.Fatal(err)
	}
	replacement, err := LstatIdentity(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(first, previous) || os.SameFile(first, replacement) {
		t.Fatal("替换后保存的身份没有继续指向原文件")
	}
}
