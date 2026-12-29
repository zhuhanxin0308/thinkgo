package process

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/operational"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/release"
)

const (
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
	return nil
}

// ChildContext 只在被托管的命令入口调用，防止 CLI 递归拉起整组进程。
func ChildContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cause := context.WithCancelCause(parent)
	cancel := func() { cause(context.Canceled) }
	if os.Getenv(managedKey) == "1" {
		os.Unsetenv(managedKey)
		if directory := os.Getenv(lifecycleKey); directory != "" {
			os.Unsetenv(lifecycleKey)
			b := &mailbox{directory: directory, commands: make(chan instruction, commandBuffer)}
			ctx = context.WithValue(ctx, mailboxKey{}, b)
			go b.read(os.Stdin, cancel)
		} else {
			go func() {
				var cmd instruction
				if json.NewDecoder(os.Stdin).Decode(&cmd) == nil && cmd.Phase == draining {
					cause(operational.ErrDrain)
					return
				}
				cancel()
			}()
		}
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
	spec      Spec
	cmd       *exec.Cmd
	done      chan struct{}
	result    error    // 关闭 done 前写入一次，监控、回滚和排空共享结果。
	final     *receipt // 清理目录前保存的排空回执，只能在 done 关闭后读取。
	input     io.WriteCloser
	directory string
	sequence  uint64
	exited    chan struct{}
}

func start(spec Spec, out io.Writer) (*child, error) {
	if spec.Digest != "" {
		got, err := release.Digest(spec.Command[0])
		if err != nil || got != spec.Digest {
			return nil, errors.New("已验签的进程制品发生变化，拒绝启动")
		}
	}
	// #nosec G204 -- 命令由项目定义，已在 Plan 中校验并解析为可执行路径。
	cmd := exec.Command(spec.Command[0], spec.Command[1:]...)
	cmd.Dir, cmd.Stdout, cmd.Stderr, cmd.WaitDelay = spec.Directory, out, out, outputDrain
	cmd.Env = spec.Environment()
	for k, v := range spec.Env {
		if !reservedEnv(k) {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	var heartbeat string
	p := &child{spec: spec, cmd: cmd, done: make(chan struct{}), exited: make(chan struct{})}
	cleanup := func() {
		if p.input != nil {
			_ = p.input.Close()
		}
		if heartbeat != "" {
			_ = os.Remove(heartbeat)
		}
		if p.directory != "" {
			_ = os.RemoveAll(p.directory)
		}
	}
	if spec.Health.Type == "heartbeat" || spec.Readiness.Type == "heartbeat" {
		file, err := os.CreateTemp("", "thinkgo-heartbeat-")
		if err != nil {
			return nil, err
		}
		heartbeat = filepath.Clean(file.Name())
		if err = file.Close(); err != nil {
			cleanup()
			return nil, err
		}
		cmd.Env = append(cmd.Env, heartbeatKey+"="+heartbeat)
		if spec.Health.Type == "heartbeat" {
			p.spec.Health.Target = heartbeat
		}
		if spec.Readiness.Type == "heartbeat" {
			p.spec.Readiness.Target = heartbeat
			_ = os.Chtimes(heartbeat, time.Unix(0, 0), time.Unix(0, 0))
		}
	}
	if spec.Handoff {
		dir, err := os.MkdirTemp("", "thinkgo-worker-*")
		if err != nil {
			cleanup()
			return nil, err
		}
		p.directory = dir
		cmd.Env = append(cmd.Env, lifecycleKey+"="+dir)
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
		close(p.exited)
		release()
		if p.spec.Handoff {
			if report, ok := p.latest(); ok && report.Phase == draining {
				p.final = &report
			}
		}
		cleanup()
		p.result = err
		close(p.done)
	}()
	return p, nil
}

func reservedEnv(key string) bool {
	switch strings.ToUpper(key) {
	case managedKey, heartbeatKey, lifecycleKey, "THINKGO_SIGNING_KEY", "THINKGO_SIGNING_KEY_FILE":
		return true
	}
	return false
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
