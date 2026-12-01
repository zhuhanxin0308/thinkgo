package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPURLVersionsPreserveModuleIdentitiesAcrossGraph(t *testing.T) {
	const rootVersion = "release+ci:二 @/#%"
	const requested = "v1.2.3+incompatible"
	const actual = "v2.1.0+incompatible"
	const pseudo = "v0.0.0-20250101000000-123456789abc"
	doc, err := buildBOM("example.org/team@a/app", rootVersion, []moduleInfo{
		{Path: "example.org/app", Main: true},
		{Path: "example.org/plain", Version: pseudo},
		{Path: "github.com/schollz/closestmatch", Version: actual},
		{Path: "example.org/old", Version: requested, Replace: &moduleInfo{Path: "example.org/new", Version: actual}},
	}, []moduleGraphEdge{
		{Parent: "example.org/app", Child: "example.org/old@" + requested},
		{Parent: "example.org/old@" + requested, Child: "github.com/schollz/closestmatch@" + actual},
		{Parent: "github.com/schollz/closestmatch@" + actual, Child: "example.org/plain@" + pseudo},
	})
	if err != nil {
		t.Fatal(err)
	}
	root := doc.Metadata.Component
	const rootID = "pkg:golang/example.org/team%40a/app@release%2Bci:%E4%BA%8C%20%40%2F%23%25"
	if root.Version != rootVersion || root.PURL != rootID || root.BomRef != rootID {
		t.Errorf("主组件版本或引用失真：%#v", root)
	}
	want := map[string]string{
		"new":          "pkg:golang/example.org/new@v2.1.0%2Bincompatible",
		"closestmatch": "pkg:golang/github.com/schollz/closestmatch@v2.1.0%2Bincompatible",
		"plain":        "pkg:golang/example.org/plain@" + pseudo,
	}
	edges := map[string]string{rootID: want["new"], want["new"]: want["closestmatch"], want["closestmatch"]: want["plain"], want["plain"]: ""}
	if len(doc.Components) != len(want) || len(doc.Dependencies) != len(edges) {
		t.Fatalf("发行清单的组件数量或依赖引用数量错误：%d, %d", len(doc.Components), len(doc.Dependencies))
	}
	for _, component := range doc.Components {
		_, version, _ := strings.Cut(component.PURL, "@")
		decoded, err := url.PathUnescape(version)
		if err != nil || component.PURL != want[component.Name] || component.BomRef != component.PURL || decoded != component.Version {
			t.Errorf("组件身份不可逆或失真：%+v, %v", component, err)
		}
		if component.Name == "new" && component.Properties[0].Value != "example.org/old@"+requested {
			t.Errorf("替换前的请求版本被改写：%v", component.Properties)
		}
	}
	for _, edge := range doc.Dependencies {
		child, ok := edges[edge.Ref]
		if !ok || child == "" && len(edge.DependsOn) != 0 || child != "" && (len(edge.DependsOn) != 1 || edge.DependsOn[0] != child) {
			t.Errorf("依赖图与组件标识不一致：%+v", edge)
		}
		delete(edges, edge.Ref)
	}
	if len(edges) != 0 {
		t.Errorf("依赖图缺少组件引用：%v", edges)
	}
}

func TestGoDiagnosticsDoNotBecomeSBOMData(t *testing.T) {
	t.Setenv("GODEBUG", "inittrace=1")
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOSUMDB", "off")
	dir := t.TempDir()
	mod := filepath.Join(dir, "go.mod")
	if err := os.WriteFile(mod, []byte("module example.test/orders\n\ngo 1.20\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	modules, listErr := listModulesAt(dir)
	if listErr != nil || len(modules) != 1 || !modules[0].Main {
		t.Errorf("诊断输出遮挡了有效的模块清单：%v", listErr)
	}
	if _, err := listModuleGraphAt(dir); err != nil {
		t.Errorf("诊断输出混入依赖图：%v", err)
	}
	output := filepath.Join(dir, "bom.json")
	if err := generateAt(output, "example.test/orders", "v1.0.0", dir, "application"); err == nil {
		if data, readErr := os.ReadFile(output); readErr != nil || !json.Valid(data) {
			t.Errorf("清单不是完整的 JSON：%v", readErr)
		}
	} else {
		t.Errorf("有效模块无法发布清单：%v", err)
	}
	t.Setenv("GODEBUG", "")
	if err := os.WriteFile(mod, []byte("module example.test/orders\nunknown-directive true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, run := range []func() error{
		func() error { _, err := listModulesAt(dir); return err },
		func() error { _, err := listModuleGraphAt(dir); return err },
	} {
		var exit *exec.ExitError
		if err := run(); !errors.As(err, &exit) || !strings.Contains(err.Error(), "unknown-directive") {
			t.Errorf("Go 失败必须保留退出原因和 stderr：%v", err)
		}
	}
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	for _, command := range []func(context.Context, string) ([]byte, error){executeGoList, executeGoModGraph} {
		if _, err := command(ctx, dir); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("已过期的执行预算未终止命令：%v", err)
		}
	}
}
