package command

import (
	"fmt"
	"go/build"
	"io"
	"strings"

	"github.com/zhuhanxin0308/thinkgo/v3/console"
	modeldb "github.com/zhuhanxin0308/thinkgo/v3/db"
)

// MakeModel 生成可由应用容器自动解析的数据模型。
type MakeModel struct {
	console.Command
}

func (c *MakeModel) Configure() {
	c.Signature = "make:model"
	c.Description = "Create a new model class with snake_case table naming"
	c.AddArgument("name", "Model type name", true)
	addApplicationSelectionOption(&c.Command)
}

func (c *MakeModel) Execute(input *console.Input, output *console.Output) error {
	target, err := normalizedGeneratorTarget(&c.Command, input, output, "")
	if err != nil {
		return fmt.Errorf("invalid model name: %w", err)
	}
	structName := target.name

	// 模型只声明结构体即可参与自动装配，构造函数仅作为显式传入数据库时的便捷入口。
	content := fmt.Sprintf(`package model

import (
	"context"

	"github.com/zhuhanxin0308/thinkgo/v3/db"
)

// %s 数据模型
// 默认表名规则：结构体名转为 snake_case，不自动复数化；表前缀由数据库配置统一追加。
type %s struct {
	*db.Model
}

// New%s 使用指定数据库创建模型；应用代码也可通过框架的 ResolveModel 自动解析。
func New%s(database *db.DB) (*%s, error) {
	m := &%s{}
	_, err := db.NewModelFor(context.Background(), database, m)
	if err != nil {
		return nil, err
	}
	return m, nil
}
`, structName, structName, structName, structName, structName, structName)

	filename, err := modelSourceFilename(structName, content)
	if err != nil {
		return fmt.Errorf("解析模型 %s 文件名失败: %w", structName, err)
	}
	if err := writeAndRefreshGeneratedApplicationSource(c.App, target, "model", filename, []byte(content)); err != nil {
		return fmt.Errorf("create model %s: %w", structName, err)
	}

	output.Success(fmt.Sprintf("Model %s created successfully.", structName))
	return nil
}

func modelSourceFilename(name, source string) (string, error) {
	base := modeldb.ToSnakeCase(name)
	// 留空 GOOS、GOARCH，让 go/build 排除所有平台专用文件，包括恰好匹配宿主的平台。
	ctx := build.Context{OpenFile: func(string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader(source)), nil
	}}
	match, err := ctx.MatchFile("", base+".go")
	if err != nil {
		return "", err
	}
	// MatchFile 也接受测试文件，生产模型必须单独避开这一后缀。
	if !match || strings.HasSuffix(base, "_test") {
		base += "_model"
	}
	return base + ".go", nil
}
