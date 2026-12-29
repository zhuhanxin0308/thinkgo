//go:build unix

package process

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

func lockBusy(err error) bool { return errors.Is(err, syscall.EWOULDBLOCK) }

func lockFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// 每个进程组有一个独立的管道读端。管理器被强制终止时，内核关闭写端，
// 组长仍在本组内，可以安全地清理所有成员，无需根据磁盘上的旧 PID 杀进程。
const groupOwner = "thinkgo-internal-process-group" // 仅由当前二进制派生的组长使用的 argv[0]。

func init() {
	if len(os.Args) != 1 || os.Args[0] != groupOwner || syscall.Getpgrp() != os.Getpid() {
		return
	}
	info, err := os.Stdin.Stat()
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		os.Exit(1)
	}
	signal.Ignore(syscall.SIGTERM, syscall.SIGINT)
	if _, err := os.Stdout.Write([]byte{1}); err != nil {
		os.Exit(1)
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	_ = syscall.Kill(0, syscall.SIGKILL)
	os.Exit(1)
}

func startGroup(cmd *exec.Cmd) (func(), error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	// #nosec G204 -- 组长只重新执行 os.Executable 返回的当前宿主，固定 argv，不运行外部命令。
	guard := exec.Command(self)
	guard.Args = []string{groupOwner}
	guard.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	input, err := guard.StdinPipe()
	if err != nil {
		return nil, err
	}
	ready, output, err := os.Pipe()
	if err != nil {
		_ = input.Close()
		return nil, err
	}
	defer ready.Close()
	guard.Stdout = output
	err = guard.Start()
	_ = output.Close()
	if err != nil {
		_ = input.Close()
		return nil, err
	}
	_ = ready.SetReadDeadline(time.Now().Add(controlTimeout))
	var ack [1]byte
	if _, err = io.ReadFull(ready, ack[:]); err != nil || ack[0] != 1 {
		_ = input.Close()
		_ = guard.Process.Kill()
		_ = guard.Wait()
		return nil, errors.New("进程组保护未就绪")
	}
	release := func() {
		_ = input.Close()
		_ = guard.Wait()
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: guard.Process.Pid}
	if err = cmd.Start(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func interruptGroup(cmd *exec.Cmd) { _ = syscall.Kill(-cmd.SysProcAttr.Pgid, syscall.SIGTERM) }
