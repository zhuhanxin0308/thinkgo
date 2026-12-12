package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/gotool"
)

// 实际编译模块内部链接的 Go 源码，并核对同一目录生成的公开清单。
func TestLocalReplacementReportsArchiveScopeForLinkedBuildInput(t *testing.T) {
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOTOOLCHAIN", "local")
	root := t.TempDir()
	app, library := filepath.Join(root, "app"), filepath.Join(root, "lib")
	for _, dir := range []string{app, library} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(app, "go.mod"), "module example.test/app\n\ngo 1.20\n\nrequire example.test/lib v1.2.3\nreplace example.test/lib => ../lib\n")
	write(filepath.Join(app, "main.go"), "package main\nimport (\"fmt\"; \"example.test/lib\")\nfunc main() { fmt.Print(lib.Message) }\n")
	write(filepath.Join(library, "go.mod"), "module example.test/lib\n\ngo 1.20\n")
	write(filepath.Join(library, "lib.go"), "package lib\n")

	componentFor := func(filename string) component {
		t.Helper()
		path := filepath.Join(root, filename+".json")
		if err := generateAt(path, "example.test/app", "v1.0.0", app, "application"); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var doc bom
		if err := json.Unmarshal(data, &doc); err != nil || len(doc.Components) != 1 || len(doc.Dependencies) != 2 {
			t.Fatalf("清单结构错误: %v, %+v", err, doc)
		}
		c := doc.Components[0]
		if len(c.Hashes) != 1 || c.Version != "" || c.PURL != "" ||
			!slices.Equal(doc.Dependencies[0].DependsOn, []string{c.BomRef}) || doc.Dependencies[1].Ref != c.BomRef {
			t.Fatalf("本地组件身份与依赖图不一致: %+v, %+v", c, doc.Dependencies)
		}
		for _, p := range c.Properties {
			if filepath.IsAbs(p.Value) || strings.Contains(p.Value, root) || strings.Contains(p.Value, "private-source") {
				t.Fatalf("清单含本地路径: %+v", p)
			}
		}
		return c
	}
	plain := componentFor("plain")
	if !slices.Contains(plain.Properties, property{Name: "go.module.hash.scope", Value: "go-module-archive-files"}) {
		t.Errorf("普通本地模块的清单未标明归档摘要范围: %+v", plain.Properties)
	}
	if slices.Contains(plain.Properties, property{Name: "go.module.local.tree.coverage", Value: "incomplete"}) {
		t.Errorf("完整归档文件集不应报告已发现省略项: %+v", plain.Properties)
	}
	target := filepath.Join(root, "private-source.go")
	for _, text := range []string{"first", "second"} {
		write(target, "package lib\nconst Message = \""+text+"\"\n")
		if text == "first" {
			if err := os.Symlink(target, filepath.Join(library, "message.go")); err != nil {
				if runtime.GOOS == "windows" && (symlinkPermissionError(err) || errors.Is(err, errors.ErrUnsupported)) {
					t.Skipf("Windows 无法创建测试用文件链接: %v", err)
				}
				t.Fatal(err)
			}
		}
		cmd := gotool.CommandContext(t.Context(), "run", ".")
		cmd.Dir = app
		output, err := cmd.Output()
		if err != nil || string(output) != text {
			t.Fatalf("实际 Go 构建未读到链接目标 %q: %q, %v", text, output, err)
		}
		linked := componentFor(text)
		if plain.BomRef != linked.BomRef || !slices.Equal(plain.Hashes, linked.Hashes) {
			t.Fatalf("归档外源码不应改变归档引用或摘要: %+v, %+v", plain, linked)
		}
		for _, want := range []property{
			{Name: "go.module.hash.scope", Value: "go-module-archive-files"},
			{Name: "go.module.local.tree.coverage", Value: "incomplete"},
			{Name: "go.module.build.inputs", Value: "unverified"},
		} {
			if !slices.Contains(linked.Properties, want) {
				t.Errorf("链接源码构建为 %q，但公开清单缺少 %+v: %+v", text, want, linked.Properties)
			}
		}
	}
}

// 嵌套模块的文件属于另一个模块，修改其内容不应改变当前归档身份或虚构实际编译输入。
func TestLocalModuleArchiveOmitsUnusedModuleWithoutChangingIdentity(t *testing.T) {
	dir := t.TempDir()
	nested := filepath.Join(dir, "private-source")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{
		filepath.Join(dir, "go.mod"):    "module example.test/lib\n\ngo 1.20\n",
		filepath.Join(nested, "go.mod"): "module example.test/internal\n\ngo 1.20\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var previous component
	for _, value := range []string{"1", "2"} {
		if err := os.WriteFile(filepath.Join(nested, "unused.go"), []byte("package internal\nconst Number = "+value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		current, err := moduleComponent(moduleInfo{Path: "example.test/lib", Replace: &moduleInfo{Path: "../lib", Dir: dir}})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(current.Properties, property{Name: "go.module.local.tree.coverage", Value: "incomplete"}) ||
			!slices.Contains(current.Properties, property{Name: "go.module.build.inputs", Value: "unverified"}) {
			t.Errorf("归档外条目只表明本地树未完整覆盖、实际编译输入未经核验: %+v", current.Properties)
		}
		if previous.BomRef != "" && (previous.BomRef != current.BomRef || !slices.Equal(previous.Hashes, current.Hashes)) {
			t.Fatalf("未使用的归档外文件改变了组件身份: %+v, %+v", previous, current)
		}
		previous = current
	}
}
