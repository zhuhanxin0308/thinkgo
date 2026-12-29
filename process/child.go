package process

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	parentGrace  = 2 * time.Minute         // 外层 CLI 被取消后，给进程管理器预留的关闭时间上限。
	managedKey   = "THINKGO_MANAGED_CHILD" // 子命令标准输入用于父进程关闭通知。
	heartbeatKey = "THINKGO_HEARTBEAT"     // 进程专属的心跳文件路径。
	outputDrain  = time.Second             // 子进程退出后等待日志管道关闭的最长时间。
)

// BindParent 在调用方取消或退出时，通过关闭管道通知命令宿主按依赖顺序关闭。
func BindParent(cmd *exec.Cmd) error {
	cmd.Stdin = nil
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	cmd.Env = append(cmd.Environ(), managedKey+"=1")
	cmd.Cancel = in.Close
	cmd.WaitDelay = parentGrace
	return nil
}

// ChildContext 只在被托管的命令入口调用，防止 CLI 递归拉起整组进程。
func ChildContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	if os.Getenv(managedKey) == "1" {
		os.Unsetenv(managedKey)
		go func() { _, _ = io.Copy(io.Discard, os.Stdin); cancel() }()
	}
	return ctx, cancel
}

// Heartbeat 应由实际执行循环调用，不能由独立于工作循环的空转计时器代发。
func Heartbeat() error {
	path := os.Getenv(heartbeatKey)
	if path == "" {
		return nil
	}
	now := time.Now()
	return os.Chtimes(path, now, now)
}

type child struct {
	spec  Spec
	cmd   *exec.Cmd
	done  chan error
	input io.WriteCloser
}

func start(spec Spec, out io.Writer) (*child, error) {
	// #nosec G204 -- 命令由项目定义，已在 Plan 中校验并解析为可执行路径。
	cmd := exec.Command(spec.Command[0], spec.Command[1:]...)
	cmd.Dir, cmd.Stdout, cmd.Stderr, cmd.WaitDelay = spec.Directory, out, out, outputDrain
	cmd.Env = slices.DeleteFunc(os.Environ(), func(v string) bool {
		key, _, _ := strings.Cut(v, "=")
		return key == managedKey || key == heartbeatKey
	})
	for k, v := range spec.Env {
		if k != managedKey && k != heartbeatKey {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	var heartbeat string
	if spec.Health.Type == "heartbeat" || spec.Readiness.Type == "heartbeat" {
		file, err := os.CreateTemp("", "thinkgo-heartbeat-")
		if err != nil {
			return nil, err
		}
		heartbeat = filepath.Clean(file.Name())
		file.Close()
		cmd.Env = append(cmd.Env, heartbeatKey+"="+heartbeat)
		if spec.Health.Type == "heartbeat" {
			spec.Health.Target = heartbeat
		}
		if spec.Readiness.Type == "heartbeat" {
			spec.Readiness.Target = heartbeat
			_ = os.Chtimes(heartbeat, time.Unix(0, 0), time.Unix(0, 0))
		}
	}
	p := &child{spec: spec, cmd: cmd, done: make(chan error, 1)}
	cleanup := func() {
		if p.input != nil {
			_ = p.input.Close()
		}
		if heartbeat != "" {
			_ = os.Remove(heartbeat)
		}
	}
	if spec.Managed {
		cmd.Env = append(cmd.Env, managedKey+"=1")
		in, err := cmd.StdinPipe()
		if err != nil {
			cleanup()
			return nil, err
		}
		p.input = in
	}
	release, err := startGroup(cmd)
	if err != nil {
		cleanup()
		return nil, err
	}
	go func() {
		err := cmd.Wait()
		release()
		cleanup()
		p.done <- err
	}()
	return p, nil
}

func (p *child) stop() {
	if p.input != nil {
		_ = p.input.Close()
	} else {
		interruptGroup(p.cmd)
	}
	timer := time.NewTimer(p.spec.StopTimeout)
	defer timer.Stop()
	select {
	case <-p.done:
	case <-timer.C:
		if err := p.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			log.Printf("停止进程 %s 失败: %v", p.spec.Name, err)
		}
		<-p.done
	}
}
