package command

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/console"
)

// Go 会将 _test 结尾的文件当作测试，并按目标系统和架构过滤带平台后缀的文件。
func TestMakeModelKeepsSpecialNamesInProductionBuilds(t *testing.T) {
	base := t.TempDir()
	writeGeneratorTestModule(t, base)
	cmd := &MakeModel{}
	cmd.SetApp(&framework.App{BasePath: base})
	// 先生成普通模型以建立应用，确保即使发现阶段成功也能检出被漏掉的类型。
	names := []string{"Linux", "LabTest", "TargetLinux", "TargetAmd64", "TargetLinuxArm64"}
	for _, name := range names {
		if err := cmd.Execute(&console.Input{Args: []string{name}}, generatorTestOutput()); err != nil {
			t.Fatalf("生成模型 %s 失败: %v", name, err)
		}
	}
	discovery := readGeneratedFile(t, base, "app", "index", applicationDiscoveryFilename)
	for _, name := range names {
		if !strings.Contains(discovery, "&applicationModel."+name+"{}") {
			t.Errorf("模型 %s 未以原类型名进入自动装配清单", name)
		}
	}
	const want = "[lab_test_model.go linux.go target_amd64_model.go target_linux_arm64_model.go target_linux_model.go]"
	for _, target := range []buildTarget{{os: "windows", arch: "amd64"}, {os: "linux", arch: "arm64"}} {
		list := exec.CommandContext(t.Context(), "go", "list", "-mod=readonly", "-find", "-f", "{{.GoFiles}}", "./app/index/model")
		list.Dir = base
		list.Env = target.environment()
		files, err := list.CombinedOutput()
		if err != nil || strings.TrimSpace(string(files)) != want {
			t.Errorf("%s/%s 的模型编译文件错误: got=%s want=%s err=%v", target.os, target.arch, files, want, err)
		}
	}
}

func TestMakeModelPreservesConflictingSource(t *testing.T) {
	base := t.TempDir()
	writeGeneratorTestModule(t, base)
	cmd := &MakeModel{}
	cmd.SetApp(&framework.App{BasePath: base})
	const original = "package model\n\ntype LabTestModel struct{}\n"
	writeDiscoveryFixture(t, base, "app/index/model/lab_test_model.go", original)
	if err := cmd.Execute(&console.Input{Args: []string{"LabTest"}}, generatorTestOutput()); !errors.Is(err, os.ErrExist) {
		t.Fatalf("模型文件冲突时应返回已存在错误: %v", err)
	}
	if got := readGeneratedFile(t, base, "app", "index", "model", "lab_test_model.go"); got != original {
		t.Fatalf("冲突时改写了用户文件: %s", got)
	}
	if _, err := os.Stat(filepath.Join(base, "app/index/model/lab_test.go")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("冲突时不应生成测试文件: %v", err)
	}
}

func TestMakeModelUsesCurrentORMConvention(t *testing.T) {
	basePath := t.TempDir()
	writeGeneratorTestModule(t, basePath)
	cmd := &MakeModel{}
	cmd.SetApp(&framework.App{
		BasePath: basePath,
	})

	input := &console.Input{
		Args: []string{"UserProfile"},
	}
	output := console.NewOutputWithWriters(io.Discard, io.Discard, false)

	if err := cmd.Execute(input, output); err != nil {
		t.Fatalf("执行模型生成命令失败: %v", err)
	}

	filename := filepath.Join(basePath, "app", "index", "model", "user_profile.go")
	content, err := os.ReadFile(filename)
	if err != nil {
		t.Fatalf("生成模型文件失败: %v", err)
	}

	text := string(content)
	if !strings.Contains(text, "type UserProfile struct") {
		t.Fatalf("模型模板应包含正确的结构体定义，实际为:\n%s", text)
	}
	if !strings.Contains(text, "*db.Model") {
		t.Fatalf("模型模板应嵌入 *db.Model，实际为:\n%s", text)
	}
	if !strings.Contains(text, `func NewUserProfile(database *db.DB) (*UserProfile, error)`) {
		t.Fatalf("可选模型构造器必须返回初始化错误，实际为:\n%s", text)
	}
	if !strings.Contains(text, `db.NewModelFor(context.Background(), database, m)`) ||
		!strings.Contains(text, `if err != nil`) ||
		strings.Contains(text, `m.Model = model`) {
		t.Fatalf("模型模板必须通过统一入口注入模型并处理错误，实际为:\n%s", text)
	}

	discovery := readGeneratedFile(t, basePath, "app", "index", applicationDiscoveryFilename)
	if !strings.Contains(discovery, `applicationModel.UserProfile`) ||
		!strings.Contains(discovery, `Models: map[string]interface{}{`) ||
		!strings.Contains(discovery, `"UserProfile": &applicationModel.UserProfile{}`) {
		t.Fatalf("新模型必须立即进入自动装配入口，实际为:\n%s", discovery)
	}
}
