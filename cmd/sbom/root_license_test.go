package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 通过真实命令入口生成清单，发布名、工作子目录及依赖的许可证均不能代替主模块的声明。
func TestSBOMRootLicenseComesFromSelectedModule(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOSUMDB", "off")
	for _, tc := range []struct {
		name, module, content, kind, wantID string
	}{
		{"显式 MIT", "example.test/orders", "SPDX-License-Identifier: MIT\r\n", "application", "MIT"},
		{"其他 SPDX 许可", "example.test/widgets", "SPDX-License-Identifier: BlueOak-1.0.0\n", "library", "BlueOak-1.0.0"},
		{"缺少声明", "example.test/orders", "", "library", ""},
		{"框架同名项目", defaultModuleName, "Apache License\nVersion 2.0, January 2004\n不同的条款\n", "library", ""},
		{"框架同名明确许可", defaultModuleName, "SPDX-License-Identifier: MIT\n", "application", "MIT"},
		{"未知 ID", "example.test/orders", "SPDX-License-Identifier: Not-A-License\n", "application", ""},
		{"例外不能单独授权", "example.test/orders", "SPDX-License-Identifier: Classpath-exception-2.0\n", "application", ""},
		{"复合声明", "example.test/orders", "SPDX-License-Identifier: MIT OR Apache-2.0\n", "application", ""},
		{"多个声明", "example.test/orders", "SPDX-License-Identifier: MIT\nSPDX-License-Identifier: Apache-2.0\n", "library", ""},
		{"部分文件提及许可", "example.test/orders", "SPDX-License-Identifier: MIT\n此许可仅适用于第三方资源。\n", "library", ""},
		{"截取前缀会漏掉条款", "example.test/orders", "SPDX-License-Identifier: MIT" + strings.Repeat(" ", 32<<10) + "其他条款", "application", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(path, content string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, path), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for _, sub := range []string{"cmd", "dependency"} {
				if err := os.Mkdir(filepath.Join(dir, sub), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			write("go.mod", "module "+tc.module+"\n\ngo 1.20\nrequire example.test/dep v1.0.0\nreplace example.test/dep => ./dependency\n")
			write("dependency/go.mod", "module example.test/dep\n\ngo 1.20\n")
			write("dependency/LICENSE", "SPDX-License-Identifier: BSD-2-Clause\n")
			write("cmd/LICENSE", "SPDX-License-Identifier: Apache-2.0\n")
			if tc.content != "" {
				write("LICENSE", tc.content)
			}
			output := filepath.Join(dir, "bom.json")
			// 省略 -module 令展示名始终是框架名，-directory 指向真实主模块的子目录。
			if err := run([]string{"-directory", filepath.Join(dir, "cmd"), "-component-type", tc.kind, "-version", "v1.0.0", "-output", output}, io.Discard); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			var result bom
			if err := json.Unmarshal(data, &result); err != nil {
				t.Fatal(err)
			}
			root := result.Metadata.Component
			if root.Name != defaultModuleName || root.Type != tc.kind || len(result.Components) != 1 || len(result.Dependencies) != 2 ||
				len(result.Dependencies[0].DependsOn) != 1 || result.Dependencies[0].DependsOn[0] != result.Components[0].BomRef || len(result.Components[0].Licenses) != 0 {
				t.Fatalf("主组件或依赖图错误：%+v", result)
			}
			if tc.wantID != "" {
				if len(root.Licenses) != 1 || root.Licenses[0].License.ID != tc.wantID {
					t.Errorf("期望主组件许可 %q，实际 %+v", tc.wantID, root.Licenses)
				}
				return
			}
			var raw struct {
				Metadata struct{ Component map[string]json.RawMessage }
			}
			if err := json.Unmarshal(data, &raw); err != nil {
				t.Fatal(err)
			}
			if licenses, ok := raw.Metadata.Component["licenses"]; ok {
				t.Errorf("主模块缺少可靠声明时应省略 licenses，实际 %s", licenses)
			}
		})
	}
}

// 主模块的链接不能把模块目录外另一份文件的声明作为本项目的许可证。
func TestSBOMRootLicenseDoesNotFollowExternalFile(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "LICENSE")
	if err := os.WriteFile(outside, []byte("SPDX-License-Identifier: MIT\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "LICENSE")); err != nil {
		if symlinkPermissionError(err) {
			t.Skipf("当前环境没有符号链接权限: %v", err)
		}
		t.Fatal(err)
	}
	doc, err := buildBOM("orders", "v1.0.0", []moduleInfo{{Path: "example.test/orders", Main: true, Dir: dir}}, nil)
	if err != nil || len(doc.Metadata.Component.Licenses) != 0 {
		t.Fatalf("模块外文件改变了主组件声明：%+v, %v", doc.Metadata.Component.Licenses, err)
	}
}

// 发行包可能在 Windows 检出。仅换行风格可以变化，在原文后追加限制也不能继续认证为框架许可证。
func TestFrameworkRootLicenseComparesWholeFile(t *testing.T) {
	licenseText, err := os.ReadFile("../../LICENSE")
	if err != nil {
		t.Fatal(err)
	}
	lf := bytes.ReplaceAll(licenseText, []byte("\r\n"), []byte("\n"))
	for _, tc := range []struct {
		name string
		text []byte
		want bool
	}{
		{"Windows 换行", bytes.ReplaceAll(lf, []byte("\n"), []byte("\r\n")), true},
		{"追加其他条款", append(bytes.Clone(lf), []byte("另附限制。\n")...), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module "+defaultModuleName+"\n\ngo 1.20\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "LICENSE"), tc.text, 0o600); err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(dir, "bom.json")
			if err := generateAt(output, "thinkgo", "v3", dir, "library"); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			var doc bom
			if err := json.Unmarshal(data, &doc); err != nil {
				t.Fatal(err)
			}
			got := doc.Metadata.Component.Licenses
			if tc.want && (len(got) != 1 || got[0].License.ID != "Apache-2.0") || !tc.want && len(got) != 0 {
				t.Fatalf("完整许可证证据不符：%+v", got)
			}
		})
	}
}
