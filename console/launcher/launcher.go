package launcher

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/console"
	"github.com/zhuhanxin0308/thinkgo/v3/console/command"
	"github.com/zhuhanxin0308/thinkgo/v3/db/connector"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/gotool"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/release"
	"github.com/zhuhanxin0308/thinkgo/v3/process"
	_ "time/tzdata" // 内置时区数据，保证 Windows CLI 制品可加载配置中的时区。
)

const (
	verifiedHostEnv              = "THINKGO_EXPECT_RUNTIME" // 只允许已装配的宿主承接生产启动，防止误签 CLI 后递归启动。
	runtimeBuildTag              = "thinkgo_runtime"
	runtimeCleanupWindow         = 2 * time.Second
	RuntimeCleanupInitialBackoff = 5 * time.Millisecond
	runtimeCleanupMaxBackoff     = 50 * time.Millisecond
	// Windows 原生错误码用于识别短暂文件占用，不将永久的路径错误当作可重试失败。
	windowsSharingViolation syscall.Errno = 32
	windowsLockViolation    syscall.Errno = 33
)

// Run 为独立工具、项目入口及嵌入宿主提供一致的可取消命令生命周期。
func Run(ctx context.Context, basePath string, args []string, stdout, stderr io.Writer, register func(*framework.App) error) error {
	return RunWithCommands(ctx, basePath, args, stdout, stderr, register)
}

// RunWithCommands 在原有生命周期中接收编译期命令实例，保留 Run 的函数类型兼容性。
func RunWithCommands(ctx context.Context, basePath string, args []string, stdout, stderr io.Writer, register func(*framework.App) error, projectCommands ...console.ICommand) (returnErr error) {
	if ctx == nil {
		return fmt.Errorf("%w: 控制台执行上下文不能为空", console.ErrInvalidInput)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, stopChild := process.ChildContext(ctx)
	defer stopChild()
	if os.Getenv(verifiedHostEnv) == "1" {
		os.Unsetenv(verifiedHostEnv)
		if register == nil {
			return errors.New("生产制品必须使用 thinkgo_runtime 标签构建")
		}
	}
	if stdout == nil || stderr == nil {
		return console.ErrInvalidOutput
	}
	if register != nil && len(args) > 0 && args[0] == command.WorkerCatalogArgument {
		return command.WriteWorkerCatalog(projectCommandBasePath(basePath), projectCommands, stdout, args[1:]...)
	}
	args = console.NormalizeInformationalArguments(args)
	preflight, err := projectCommandConsole(nil, io.Discard, io.Discard, nil)
	if err != nil {
		return err
	}
	if projectCommands == nil && needsProjectCommands(args, preflight) {
		production, err := command.ProductionMode(projectCommandBasePath(basePath))
		if err != nil {
			return err
		}
		if production && register == nil {
			return RunRuntime(ctx, basePath, args, stdout, stderr)
		}
		if !production {
			commands, err := command.DiscoverProjectCommandsContext(ctx, projectCommandBasePath(basePath))
			if err != nil {
				return fmt.Errorf("发现项目命令失败: %w", err)
			}
			if len(commands) > 0 {
				return runProjectCommandHost(ctx, basePath, args, stdout, stderr, commands, false)
			}
		}
	}
	for _, current := range projectCommands {
		if err := preflight.Register(current); err != nil {
			return fmt.Errorf("注册项目命令失败: %w", err)
		}
	}
	if err := preflight.SetOutput(console.NewOutputWithAutoColor(stdout, stderr)); err != nil {
		return err
	}
	custom, err := projectCommandForExecution(ctx, args, projectCommands)
	if err != nil {
		return err
	}
	if isProjectCommandInformation(args) {
		return preflight.RunContext(ctx, args...)
	}
	if custom == nil && !isBuiltinCommand(args[0]) {
		return preflight.RunContext(ctx, args...)
	}
	if custom != nil && register == nil {
		return ErrProjectCommandRequiresBusiness
	}
	if register == nil && NeedsBusiness(args) {
		return RunRuntime(ctx, basePath, args, stdout, stderr)
	}
	application, err := buildApplication(basePath, args, register, custom)
	if err != nil {
		return err
	}
	defer func() {
		returnErr = errors.Join(returnErr, application.Close())
	}()

	cli, err := projectCommandConsole(application, stdout, stderr, projectCommands)
	if err != nil {
		return err
	}
	return cli.RunContext(command.WithProcesses(ctx, projectCommands), args...)
}

// BuildApplication 构造并初始化与 HTTP 入口相同的项目 App。
func BuildApplication(basePath string, args []string, register func(*framework.App) error) (*framework.App, error) {
	return buildApplication(basePath, args, register, nil)
}

func buildApplication(basePath string, args []string, register func(*framework.App) error, custom console.ICommand) (*framework.App, error) {
	skipDatabase := !NeedsDatabase(args)
	if dependency, ok := custom.(interface{ RequiresDatabase() bool }); ok {
		skipDatabase = !dependency.RequiresDatabase()
	}
	if !skipDatabase {
		connector.RegisterBuiltins()
	}
	var application *framework.App
	if skipDatabase {
		if basePath == "" {
			application = framework.NewConsoleAppUninitialized()
		} else {
			application = framework.NewConsoleAppUninitialized(basePath)
		}
	} else {
		if basePath == "" {
			application = framework.NewApp()
		} else {
			application = framework.NewApp(basePath)
		}
	}
	// 源码生成只需要项目根目录，避免依赖数据库、配置或业务 Provider 的启动副作用。
	if NeedsOnlySource(args) {
		return application, nil
	}
	if SkipsConfigurationCache(args) {
		application.SkipConfigurationCache()
	}
	if NeedsBusiness(args) || custom != nil {
		if register == nil {
			return nil, errors.Join(fmt.Errorf("业务命令需要 %s 构建标签", runtimeBuildTag), application.Close())
		}
		if err := register(application); err != nil {
			return nil, errors.Join(fmt.Errorf("应用装配失败: %w", err), application.Close())
		}
	}
	if err := application.Initialize(); err != nil {
		return nil, errors.Join(fmt.Errorf("应用初始化失败: %w", err), application.Close())
	}
	if err := application.BootProviders(); err != nil {
		return nil, errors.Join(fmt.Errorf("应用服务启动失败: %w", err), application.Close())
	}
	return application, nil
}

// NeedsOnlySource 保证源码工具和帮助不受业务配置或启动状态影响。
func NeedsOnlySource(args []string) bool {
	if len(args) == 0 {
		return true
	}
	switch args[0] {
	case "build", "create", "service:discover", command.OpenAPIGenerateSignature, "version", "help", "list",
		"process:status", "process:stop", "process:restart", "process:logs", "process:reload", "process:upgrade", "process:rollback", "process:drain":
		return true
	default:
		return false
	}
}

// NeedsBusiness 只为执行编译期业务清单的命令装配业务包。
func NeedsBusiness(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "run", "process:start", "migrate", "migrate:rollback", "migrate:status", "deploy:check", "route:list", "route:export", "schema:validate", "config:dump", "optimize", "optimize:config", "optimize:route", "optimize:schema", "clear":
		return true
	default:
		return false
	}
}

// RunRuntime 编译并运行项目宿主，取消时终止子进程并清理临时目录。
func RunRuntime(ctx context.Context, basePath string, args []string, stdout, stderr io.Writer) (returnErr error) {
	base, err := filepath.Abs(basePath)
	if err != nil {
		return err
	}
	supervised := len(args) > 0 && (args[0] == "run" || args[0] == "process:start")
	directory, err := os.MkdirTemp("", "thinkgo-cli-*")
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, RemoveRuntimeDirectory(directory)) }()
	executable, err := command.StageProduction(base, directory, release.Current)
	if err != nil {
		return err
	}
	signed := executable != ""
	if !signed {
		if supervised {
			if err := command.RefreshControllerDiscovery(&framework.App{BasePath: base, ApplicationPath: filepath.Join(base, "app")}); err != nil {
				return err
			}
		}
		executable = filepath.Join(directory, release.Filename())
		// 使用当前激活 Go 工具链并强制关闭 GOWORK，避免宿主工作区或工具链降级干扰项目宿主编译。
		build := gotool.CommandContext(ctx, "build", "-mod=readonly", "-tags="+runtimeBuildTag, "-o", executable, "./cmd/think")
		build.Dir, build.Stdout, build.Stderr = base, stdout, stderr
		if err := build.Run(); err != nil {
			return errors.Join(fmt.Errorf("编译业务命令宿主失败: %w", err), ctx.Err())
		}
	} else if len(args) > 0 && args[0] == "run" {
		hasNoReload := false
		for _, arg := range args {
			if arg == "--no-reload" {
				hasNoReload = true
			}
			if strings.HasPrefix(arg, "--no-reload=") {
				return errors.New("生产模式不允许覆盖热重载策略")
			}
		}
		if !hasNoReload {
			args = append(args, "--no-reload")
		}
	}
	// #nosec G204 G702 -- 只启动本次构建的独占宿主，用户参数按 argv 原样传递，不拼接命令或执行 shell。
	child := exec.CommandContext(ctx, executable, args...)
	child.Dir, child.Stdin, child.Stdout, child.Stderr = base, os.Stdin, stdout, stderr
	child.Env = (process.Spec{}).Environment()
	if signed {
		child.Env = append(child.Env, verifiedHostEnv+"=1")
	}
	if supervised {
		if err := process.BindParent(child); err != nil {
			return err
		}
	}
	return errors.Join(child.Run(), ctx.Err())
}

// RemoveRuntimeDirectory 等待 Windows 已退出进程的映像句柄释放，并保留最终清理错误。
func RemoveRuntimeDirectory(directory string) error {
	deadline := time.Now().Add(runtimeCleanupWindow)
	backoff := RuntimeCleanupInitialBackoff
	for {
		err := os.RemoveAll(directory)
		if err == nil || runtime.GOOS != "windows" || time.Now().After(deadline) {
			return err
		}
		if !errors.Is(err, os.ErrPermission) && !errors.Is(err, windowsSharingViolation) && !errors.Is(err, windowsLockViolation) {
			return err
		}
		time.Sleep(min(backoff, time.Until(deadline)))
		backoff = min(backoff*2, runtimeCleanupMaxBackoff)
	}
}

// NeedsDatabase 判断命令是否需要显式数据库初始化。
func NeedsDatabase(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "run", "migrate", "migrate:rollback", "migrate:status", "deploy:check", "optimize", "optimize:schema":
		return true
	case "schema:validate":
		definition := &command.SchemaValidate{}
		definition.Configure()
		input := console.NewInput(args[1:]...)
		if err := input.Parse(definition.GetArgumentDefinitions(), definition.GetOptionDefinitions()); err != nil {
			return false
		}
		return strings.TrimSpace(input.GetOption("table")) != ""
	default:
		return false
	}
}

// SkipsConfigurationCache 判断命令是否必须忽略已有 runtime 配置缓存以支持清理或重建。
func SkipsConfigurationCache(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "clear", "optimize", "optimize:config":
		return true
	default:
		return false
	}
}

// RegisterCommands 注册全部内置命令，任何定义冲突都会阻止 CLI 启动。
func RegisterCommands(cli *console.Console) error {
	if cli == nil {
		return fmt.Errorf("%w: Console 不能为空", console.ErrInvalidCommand)
	}
	for _, current := range command.BuiltinCommands(cli) {
		if err := cli.Register(current); err != nil {
			return fmt.Errorf("注册内置命令失败: %w", err)
		}
	}
	return nil
}
