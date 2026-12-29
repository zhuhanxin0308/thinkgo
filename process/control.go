package process

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	controlTimeout      = 10 * time.Second // 本机管理连接最大等待时间。
	controlRequestLimit = 4096             // 单次管理指令的最大字节数。
	controlIDBytes      = 16               // 项目标识取摘要的前 16 字节，给本机套接字路径留出空间。
)

type request struct{ Key, Action, Name string }
type Reply struct {
	Processes []Status `json:"processes,omitempty"`
	Logs      string   `json:"logs,omitempty"`
	Error     string   `json:"error,omitempty"`
}

func controlPath(root string) (string, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" {
		abs = strings.ToLower(abs)
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte(abs))
	return filepath.Join(dir, "thinkgo", "process", fmt.Sprintf("%x", digest[:controlIDBytes])), nil
}

// TryLock 用于同一项目不同进程间的非阻塞互斥。锁忙返回空释放函数，进程退出自动释放。
func TryLock(root, name string) (func(), error) {
	path, err := controlPath(root)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(name))
	file, err := os.OpenFile(fmt.Sprintf("%s-%x.lock", path, digest[:controlIDBytes]), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = lockFile(file); err != nil {
		closeErr := file.Close()
		if lockBusy(err) {
			return nil, closeErr
		}
		return nil, errors.Join(err, closeErr)
	}
	return func() { _ = file.Close() }, nil
}

// 本机套接字与一次性凭证只保存在当前用户的缓存目录。进程退出后操作系统释放锁。
func (m *Manager) listen() (func(), error) {
	path, err := controlPath(m.root)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	dir, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	lock, err := dir.OpenFile(filepath.Base(path)+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = lockFile(lock); err != nil {
		return nil, errors.Join(fmt.Errorf("该项目已有运行中的进程管理器或无法加锁: %w", err), lock.Close())
	}
	// 只有取得项目锁后才能清理崩溃残留的套接字。
	socket := path + ".sock"
	if info, e := os.Lstat(socket); e == nil && info.Mode()&os.ModeSocket != 0 {
		_ = os.Remove(socket)
	}
	l, err := net.Listen("unix", socket)
	if err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	key := rand.Text()
	var serving sync.WaitGroup
	cleanup := func() { _ = l.Close(); serving.Wait(); _ = os.Remove(socket); _ = os.Remove(path); _ = lock.Close() }
	err = dir.WriteFile(filepath.Base(path), []byte(key), 0600)
	if err != nil {
		cleanup()
		return nil, err
	}
	serving.Go(func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			serving.Go(func() { m.serve(conn, key) })
		}
	})
	return cleanup, nil
}

func (m *Manager) serve(conn net.Conn, key string) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(controlTimeout))
	var req request
	if json.NewDecoder(io.LimitReader(conn, controlRequestLimit)).Decode(&req) != nil || subtle.ConstantTimeCompare([]byte(req.Key), []byte(key)) != 1 {
		return
	}
	_ = conn.SetDeadline(time.Time{})
	var reply Reply
	var err error
	switch req.Action {
	case "status":
		for _, s := range m.Status() {
			if req.Name == "" || s.Name == req.Name {
				reply.Processes = append(reply.Processes, s)
			}
		}
		if len(reply.Processes) == 0 && req.Name != "" {
			err = errors.New("未找到进程")
		}
	case "logs":
		reply.Logs, err = m.Logs(req.Name)
	default:
		err = m.Action(req.Action, req.Name)
		if err == nil && (req.Action == "upgrade" || req.Action == "rollback") {
			reply.Processes = m.Status()
		}
	}
	if err != nil {
		reply.Error = err.Error()
	}
	// Windows 上写完立即关闭本地套接字可能丢失最后一帧。等客户端读完并主动关闭连接。
	_ = conn.SetDeadline(time.Now().Add(controlTimeout))
	if json.NewEncoder(conn).Encode(reply) == nil {
		_, _ = io.CopyN(io.Discard, conn, 1)
	}
}

// Control 只允许管理现有进程，协议没有命令行或环境变量参数。
func Control(root, action, name string) (Reply, error) {
	return ControlContext(context.Background(), root, action, name)
}

// ControlContext 可中断本地等待，已进入交接的管理器仍负责完成切换或恢复。
func ControlContext(ctx context.Context, root, action, name string) (Reply, error) {
	var reply Reply
	path, err := controlPath(root)
	if err != nil {
		return reply, err
	}
	dir, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return reply, errors.New("当前项目没有运行中的进程管理器")
	}
	defer dir.Close()
	raw, err := dir.ReadFile(filepath.Base(path))
	if err != nil {
		return reply, errors.New("当前项目没有运行中的进程管理器")
	}
	if len(raw) == 0 {
		return reply, errors.New("本机管理信息无效")
	}
	dialer := net.Dialer{Timeout: controlTimeout}
	conn, err := dialer.DialContext(ctx, "unix", path+".sock")
	if err != nil {
		return reply, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetDeadline(time.Now().Add(controlTimeout))
	if err = json.NewEncoder(conn).Encode(request{string(raw), action, name}); err != nil {
		return reply, err
	}
	if action == "reload" || action == "upgrade" || action == "rollback" || action == "drain" {
		_ = conn.SetReadDeadline(time.Time{})
	}
	err = json.NewDecoder(conn).Decode(&reply)
	if ctx.Err() != nil {
		return reply, ctx.Err()
	}
	if reply.Error != "" {
		err = errors.New(reply.Error)
	}
	return reply, err
}
