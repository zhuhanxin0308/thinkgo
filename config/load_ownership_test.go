package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestConfigLoadRetainsIndependentNamespaces 验证批量及单文件合并时已有快照和无关配置不变。
func TestConfigLoadRetainsIndependentNamespaces(t *testing.T) {
	dir := t.TempDir()
	app := filepath.Join(dir, "app.json")
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := NewConfig()
	if err := cfg.Set("unrelated.rules", []int{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.LoadAll(dir); err != nil {
		t.Fatal(err)
	}
	write(app, `{"mode":"live","routes":{"before":true}}`)
	write(filepath.Join(dir, "cache.json"), `{"on":true}`)
	if err := cfg.LoadAll(dir); err != nil {
		t.Fatal(err)
	}
	old := cfg.Clone()
	if !cfg.Has("app.routes.before") {
		t.Fatal("预热的路径没有载入")
	}
	write(app, `{"routes":{"after":["orders"]}}`)
	if err := cfg.Load(app, "APP"); err != nil {
		t.Fatal(err)
	}
	if cfg.Has("app.routes.before") || cfg.Get("app.mode") != "live" || cfg.Get("cache.on") != true || !old.Has("app.routes.before") || old.Has("app.routes.after") {
		t.Fatal("发布新命名空间时未保持一级覆盖或已有快照")
	}
	cfg.Get("app.routes.after").([]any)[0] = "caller changed"
	cfg.Get("unrelated.rules").([]int)[0] = 9
	if cfg.Get("app.routes.after").([]any)[0] != "orders" || cfg.Get("unrelated.rules").([]int)[0] != 1 {
		t.Fatal("文件值或无关列表被读取方改写")
	}
}

// BenchmarkConfigFileOwnership 测量真实目录和文件加载中未覆盖集合及新解析内容的分配。
func BenchmarkConfigFileOwnership(b *testing.B) {
	for _, size := range []int{128, 8192} {
		for _, variant := range []string{"空目录", "小覆盖", "新集合"} {
			b.Run(variant+"/"+strconv.Itoa(size), func(b *testing.B) {
				cfg := NewConfig()
				dir := b.TempDir()
				file := filepath.Join(dir, "app.json")
				if err := cfg.Set("unrelated.rules", make([]int, size)); err != nil {
					b.Fatal(err)
				}
				content := `{"name":"app"}`
				if variant == "新集合" {
					content = `{"rules":[` + strings.Repeat(`{"enabled":true},`, size-1) + `{"enabled":true}]}`
				}
				if variant != "空目录" {
					if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportAllocs()
				for b.Loop() {
					var err error
					if variant == "新集合" {
						err = cfg.Load(file, "app")
					} else {
						err = cfg.LoadAll(dir)
					}
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
