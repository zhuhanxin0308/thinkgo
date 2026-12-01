package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestConfigBatchChargesOpenedFileBytes 模拟目录预检后文件变化，在小预算下核对实际读取量和回滚。
func TestConfigBatchChargesOpenedFileBytes(t *testing.T) {
	const scanned = `{"name":"ok"}`
	for _, tc := range []struct {
		name    string
		updated string
		over    bool
	}{{"正好用完", scanned, false}, {"缩小", `{"name":"y"}`, false}, {"增长一字节", scanned + "\n", true}, {"新增损坏内容也先受预算限制", scanned + "!", true}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			candidates := []configFileCandidate{{filepath.Join(dir, "a.json"), "a"}, {filepath.Join(dir, "b.json"), "b"}}
			var budget int64
			for _, candidate := range candidates {
				if err := os.WriteFile(candidate.path, []byte(scanned), 0o600); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(candidate.path)
				if err != nil {
					t.Fatal(err)
				}
				budget += info.Size()
			}
			if err := os.WriteFile(candidates[1].path, []byte(tc.updated), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := NewConfig()
			if err := cfg.Set("a.name", "before"); err != nil {
				t.Fatal(err)
			}
			err := cfg.loadCandidates(candidates, budget)
			if tc.over {
				if !errors.Is(err, ErrConfigTotalTooLarge) || cfg.Get("a.name") != "before" || cfg.Has("b") {
					t.Fatalf("超出实际预算时应回滚已读文件: err=%v", err)
				}
			} else if err != nil || cfg.Get("a.name") != "ok" || !cfg.Has("b.name") {
				t.Fatalf("实际字节数未超预算的文件未发布: %v", err)
			}
		})
	}
}
