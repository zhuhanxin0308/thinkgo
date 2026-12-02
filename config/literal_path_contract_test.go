package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func writeLiteralConfigFixture(t *testing.T, directory, name, content string) string {
	t.Helper()
	path := filepath.Join(directory, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// 文件、动态映射与点路径必须使用同一键身份，空白不能把两个业务字段合并。
func TestConfigLiteralWhitespaceAcrossWritePaths(t *testing.T) {
	const fixture = `{"Feature":{"Label":"plain"," LABEL ":"spaced","nil ":null}," ":"space-only"}`
	for _, mode := range []string{"root", "namespace", "directory", "map"} {
		t.Run(mode, func(t *testing.T) {
			cfg := NewConfig()
			directory := t.TempDir()
			prefix := ""
			var err error
			switch mode {
			case "root":
				err = cfg.Load(writeLiteralConfigFixture(t, directory, "source.json", fixture), "")
			case "namespace":
				prefix = " settings ."
				err = cfg.Load(writeLiteralConfigFixture(t, directory, "source.json", fixture), " Settings ")
			case "directory":
				prefix = " settings ."
				writeLiteralConfigFixture(t, directory, " Settings .json", fixture)
				err = cfg.LoadAll(directory)
			case "map":
				prefix = " settings ."
				err = cfg.Set(" Settings ", map[string]any{
					"Feature": map[string]any{"Label": "plain", " LABEL ": "spaced", "nil ": nil},
					" ":       "space-only",
				})
			}
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if got := cfg.GetString(prefix+"feature.label", "missing"); got != "plain" {
					t.Fatalf("普通字段得到 %q", got)
				}
				if got := cfg.GetString(prefix+"FEATURE. LABEL ", "missing"); got != "spaced" {
					t.Fatalf("带空白的字段得到 %q", got)
				}
				if got := cfg.GetString(prefix+" ", "missing"); got != "space-only" {
					t.Fatalf("纯空白键被当成根路径：%q", got)
				}
				if !cfg.Has(prefix+"feature.nil ") || cfg.Get(prefix+"feature.nil ", "missing") != nil || cfg.Has(prefix+"feature.nil") {
					t.Fatal("显式 nil 或空白键的存在性错误")
				}
			}
			want := map[string]any{"label": "plain", " label ": "spaced", "nil ": nil}
			if got := cfg.GetMap(prefix + "feature"); !reflect.DeepEqual(got, want) {
				t.Fatalf("字典中的键身份已改变：%#v", got)
			}
			if err := cfg.Set(prefix+"feature. LABEL ", "updated"); err != nil {
				t.Fatal(err)
			}
			if cfg.GetString(prefix+"feature. label ") != "updated" || cfg.GetString(prefix+"feature.label") != "plain" {
				t.Fatal("点路径写入修改了错误字段或没有使缓存失效")
			}
			snapshot := cfg.GetMap(prefix + "feature")
			snapshot[" label "] = "external"
			if cfg.GetString(prefix+"feature. label ") != "updated" {
				t.Fatal("字典快照修改泄漏到配置")
			}
		})
	}
}

// 只有空字符串代表根；合法段里的空白保留，空段仍明确拒绝。
func TestConfigLiteralWhitespacePathWritesAndRoot(t *testing.T) {
	cfg := NewConfig()
	for path, value := range map[string]string{
		"feature.label":   "plain",
		"feature. label ": "spaced",
		"feature. .leaf":  "nested-space",
		" ":               "root-space",
	} {
		if err := cfg.Set(path, value); err != nil {
			t.Fatal(err)
		}
	}
	for path, want := range map[string]string{
		"FEATURE.LABEL":   "plain",
		"FEATURE. LABEL ": "spaced",
		"feature. .leaf":  "nested-space",
		" ":               "root-space",
	} {
		if !cfg.Has(path) || cfg.GetString(path) != want {
			t.Fatalf("点路径 %q 没有取回写入值 %q", path, want)
		}
	}
	before := cfg.Get("")
	for _, path := range []string{"", ".feature", "feature.", "feature..label"} {
		if err := cfg.Set(path, "invalid"); !errors.Is(err, ErrConfigInvalidPath) {
			t.Fatalf("路径 %q 应被拒绝，实际错误 %v", path, err)
		}
	}
	if !cfg.Has("") || !reflect.DeepEqual(before, cfg.Get("")) {
		t.Fatal("失败写入改变了根快照")
	}
}

// 同一字面键仍大小写不敏感，冲突必须在发布前被拒绝。
func TestConfigLiteralWhitespaceDuplicateIsAtomic(t *testing.T) {
	const duplicate = `{"Feature":{" Label ":"first"," LABEL ":"second"}}`
	for _, mode := range []string{"file", "directory", "map"} {
		t.Run(mode, func(t *testing.T) {
			cfg := NewConfig()
			if err := cfg.Set("stable", "before"); err != nil {
				t.Fatal(err)
			}
			before := cfg.Get("")
			directory := t.TempDir()
			var err error
			switch mode {
			case "file":
				err = cfg.Load(writeLiteralConfigFixture(t, directory, "source.json", duplicate), "")
			case "directory":
				writeLiteralConfigFixture(t, directory, "a-good.json", `{"ok":true}`)
				writeLiteralConfigFixture(t, directory, "z-bad.json", duplicate)
				err = cfg.LoadAll(directory)
			case "map":
				err = cfg.Set("feature", map[string]any{" Label ": "first", " LABEL ": "second"})
			}
			if !errors.Is(err, ErrConfigDuplicateKey) || !reflect.DeepEqual(before, cfg.Get("")) {
				t.Fatalf("冲突应原子拒绝：错误 %v，配置 %#v", err, cfg.Get(""))
			}
		})
	}
}

func TestConfigLiteralWhitespaceEnvironmentPath(t *testing.T) {
	cfg := NewConfig()
	if err := cfg.Set("feature", map[string]any{"label": "plain", " label ": "spaced"}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ApplyEnvironment(environmentStub{"FEATURE_ LABEL ": "override"}); err != nil {
		t.Fatal(err)
	}
	if cfg.GetString("feature. label ") != "override" || cfg.GetString("feature.label") != "plain" {
		t.Fatal("环境覆盖与字面点路径指向不同字段")
	}
}
