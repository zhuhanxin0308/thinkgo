package main

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// 在兼容子进程中用真实 go list 与 LICENSE 验证长路径主组件，与默认宿主的长路径设置隔离。
func TestSBOMLicenseInWindowsLongPath(t *testing.T) {
	const child = "THINKGO_TEST_SBOM_WINDOWS_LONG_PATH"
	if os.Getenv(child) == "" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSBOMLicenseInWindowsLongPath$", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1", "__COMPAT_LAYER=Win8RTM")
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("长路径 SBOM 子进程失败：%v\n%s", err, output)
		}
		return
	}
	dir := t.TempDir()
	units, err := windows.UTF16FromString(dir)
	if err != nil {
		t.Fatal(err)
	}
	// 目录和 go.mod 保持在传统上限内，只有多一个字符的 LICENSE 路径越界。
	if padding := windows.MAX_PATH - len(`\go.mod`) - len(units) - 1; padding > 0 {
		dir = filepath.Join(dir, strings.Repeat("d", padding))
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.test/orders\n\ngo 1.20\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "LICENSE")
	units, err = windows.UTF16FromString(path)
	if err != nil || len(units) <= windows.MAX_PATH || strings.HasPrefix(path, `\\?\`) {
		t.Fatalf("未构造出超长的普通 Win32 许可证路径：%q, %v", path, err)
	}
	if err := os.WriteFile(path, []byte("SPDX-License-Identifier: MIT\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "bom.json")
	if err := run([]string{"-directory", dir, "-module", "example.test/orders", "-version", "v1", "-output", output}, io.Discard); err != nil {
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
	if got := doc.Metadata.Component.Licenses; len(got) != 1 || got[0].License.ID != "MIT" {
		t.Fatalf("超长路径上可读取的许可证未进入主组件：%+v", got)
	}
}
