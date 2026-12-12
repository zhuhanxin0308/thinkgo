package command

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/zhuhanxin0308/thinkgo/v3/console"
)

// MakeService 生成服务提供者源码。
type MakeService struct {
	console.Command
}

// Configure 配置服务生成命令。
func (c *MakeService) Configure() {
	c.Signature = "make:service"
	c.Description = "Create a new service class"
	c.AddArgument("name", "Service type name", true)
	addApplicationSelectionOption(&c.Command)
}

// Execute 校验名称后安全创建服务文件。
func (c *MakeService) Execute(input *console.Input, output *console.Output) error {
	target, err := normalizedGeneratorTarget(&c.Command, input, output, "")
	if err != nil {
		return fmt.Errorf("invalid service name: %w", err)
	}
	name := target.name
	// 使用完整目录区分同名服务，显式解析时各个平台都使用点分名称。
	key := strings.ReplaceAll(filepath.ToSlash(filepath.Join("service", target.directory, name)), "/", ".")

	// 模板使用与 ThinkPHP AppService 一致的服务装配会话。
	content := fmt.Sprintf(`package service

import "github.com/zhuhanxin0308/thinkgo/v3"

// %s 服务。
type %s struct {
	framework.Service
}

// Register 将服务实例注册到容器，供控制器、命令和其它服务复用。
func (s *%s) Register(registration *framework.ServiceRegistration) error {
	return registration.Instance(%q, s)
}

// Boot 确认服务持有当前应用实例。
func (s *%s) Boot() error {
	if s.App() == nil {
		return framework.ErrNilApplication
	}
	return nil
}
`, name, name, name, key, name)

	if err := writeGeneratedAppSource(c.App, target, "service", lowerGoFilename(name), []byte(content)); err != nil {
		return fmt.Errorf("create service %s: %w", name, err)
	}

	output.Success(fmt.Sprintf("Service %s created successfully.", name))
	return nil
}
