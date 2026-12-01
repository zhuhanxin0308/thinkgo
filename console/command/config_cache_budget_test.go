package command

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/config"
	"github.com/zhuhanxin0308/thinkgo/v3/console"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/snapshot"
)

// TestOptimizeConfigPreflightsAllApplications 在较晚应用失败时也保留前面应用原先可启动的缓存。
func TestOptimizeConfigPreflightsAllApplications(t *testing.T) {
	for _, test := range []struct {
		name    string
		prepare func(*testing.T, string)
		want    error
	}{
		{"合计大小超限", func(t *testing.T, dir string) {
			value := `{"description":"` + strings.Repeat("a", 5<<20) + `"}`
			for _, name := range []string{"first.json", "second.json"} {
				writeNativeConfigCacheFile(t, filepath.Join(dir, name), value)
			}
		}, config.ErrConfigFileTooLarge},
		{"命名空间增加深度", func(t *testing.T, dir string) {
			value := strings.Repeat(`{"key":`, snapshot.MaxDepth) + "1" + strings.Repeat("}", snapshot.MaxDepth)
			writeNativeConfigCacheFile(t, filepath.Join(dir, "nested.json"), value)
		}, config.ErrConfigJSONTooDeep},
	} {
		t.Run(test.name, func(t *testing.T) {
			projectPath := t.TempDir()
			writeNativeConfigCacheSources(t, projectPath, "old")
			project, _ := newNativeConfigCacheProject(t, projectPath, "")
			if err := project.Initialize(); err != nil {
				t.Fatal(err)
			}
			optimizeNativeConfigCaches(t, project)
			before := make(map[string][]byte)
			for _, app := range []string{"", "index", "admin"} {
				path := filepath.Join(projectPath, "runtime", app, "config.json")
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				before[path] = data
			}
			writeNativeConfigCacheSources(t, projectPath, "new")
			dir := filepath.Join(projectPath, "app", "index", "config")
			test.prepare(t, dir)
			if err := config.NewConfig().LoadAll(dir); err != nil {
				t.Fatalf("源配置本身应能成功加载: %v", err)
			}
			command := &OptimizeConfig{Command: console.Command{App: project}}
			var output bytes.Buffer
			err := command.Execute(console.NewInput(), console.NewOutputWithWriters(&output, &output, false))
			if !errors.Is(err, test.want) || strings.Contains(output.String(), "Succeed!") {
				t.Fatalf("应在发布前拒绝不可读取的整批缓存: %v %s", err, output.String())
			}
			for path, want := range before {
				if got, err := os.ReadFile(path); err != nil || !bytes.Equal(want, got) {
					t.Fatalf("原配置缓存已改变: %s %v", path, err)
				}
			}
		})
	}
}
