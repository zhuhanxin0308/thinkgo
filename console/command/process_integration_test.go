package command

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/process"
)

// 用框架自己的项目模板和真实 CLI 验证新项目首次启动。测试只占用本机随机端口。
func TestProcessApplication(t *testing.T) {
	if testing.Short() {
		t.Skip("需要编译下游项目")
	}
	const module = "example.com/managed" // 临时应用模块。
	base := t.TempDir()
	sources, err := projectSources(module)
	if err != nil {
		t.Fatal(err)
	}
	for path, data := range sources {
		writeDiscoveryFixture(t, base, path, string(data))
	}
	writeDiscoveryModuleFixture(t, base, module)
	for path, src := range nativeApplicationBuildSources("admin") {
		writeDiscoveryFixture(t, base, path, src)
	}
	writeDiscoveryFixture(t, base, "app/admin/schedule/owner.go", `package schedule
import("context";"os";"github.com/zhuhanxin0308/thinkgo/v3/schedule";"github.com/zhuhanxin0308/thinkgo/v3/worker")
type Owner struct{schedule.Task}
func(j *Owner)Configure(){j.Name="admin.owner";j.EverySeconds(1)}
func(j *Owner)Execute(ctx context.Context)error{return os.WriteFile("owner",[]byte(worker.App(ctx).CurrentApplicationName()),0600)}
`)
	writeDiscoveryFixture(t, base, "app/index/schedule/once.go", `package schedule
import("context";"os";"github.com/zhuhanxin0308/thinkgo/v3/schedule")
type Once struct{schedule.Task}
func(j *Once)Configure(){j.Name="example.tick";j.EverySeconds(1)}
func(j *Once)Execute(ctx context.Context)error{return os.WriteFile("tick",[]byte("alive"),0600)}
`)
	writeDiscoveryFixture(t, base, "app/index/command/ordinary.go", `package command
import("os";"github.com/zhuhanxin0308/thinkgo/v3/console")
type Ordinary struct{console.Command}
func(c *Ordinary)Configure(){c.Signature="ordinary:work";c.Description="普通命令"}
func(c *Ordinary)Execute(*console.Input,*console.Output)error{return os.WriteFile("unwanted",nil,0600)}
`)
	exe := filepath.Join(base, "testcli")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	cmd := func(args ...string) *exec.Cmd {
		c := exec.CommandContext(ctx, args[0], args[1:]...)
		c.Dir = base
		c.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
		return c
	}
	if out, err := cmd("go", "build", "-mod=mod", "-o", exe, "./cmd/think").CombinedOutput(); err != nil {
		t.Fatalf("准备 CLI 失败 %v: %s", err, out)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	listener.Close()
	var output bytes.Buffer
	runner := cmd(exe, "run", "--no-reload", "--host", "127.0.0.1", "--port", port)
	runner.Stdout, runner.Stderr = &output, &output
	if err := runner.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- runner.Wait(); close(done) }()
	defer func() {
		_, _ = process.Control(base, "stop", "")
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			cancel()
			<-done
		}
		if t.Failed() {
			t.Log(output.String())
		}
	}()
	client := http.Client{Timeout: time.Second}
	deadline := time.Now().Add(90 * time.Second)
	for {
		select {
		case err := <-done:
			t.Fatalf("命令提前退出 %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("定时任务或 HTTP 未能启动")
		}
		if data, err := os.ReadFile(filepath.Join(base, "tick")); err == nil && string(data) == "alive" {
			resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%s/", port))
			if err == nil {
				resp.Body.Close()
				if _, e := os.Stat(filepath.Join(base, "owner")); resp.StatusCode == http.StatusOK && e == nil {
					break
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(base, "unwanted")); !os.IsNotExist(err) {
		t.Fatal("普通命令被意外执行")
	}
	if name, err := os.ReadFile(filepath.Join(base, "owner")); err != nil || string(name) != "admin" {
		t.Fatalf("任务使用了错误的应用 %q %v", name, err)
	}
	reply, err := process.Control(base, "status", "")
	if err != nil || len(reply.Processes) != 2 || reply.Processes[1].Name != process.Schedule {
		t.Fatal(reply, err)
	}
	// 先模拟无效策略，验证旧进程不变。随后关闭再启用调度，确认 HTTP 未受影响。
	httpPID := reply.Processes[0].PID
	oldPID := reply.Processes[1].PID
	const newFile = "app/admin/schedule/added.go" // 升级时首次加入的调度任务。
	writeDiscoveryFixture(t, base, newFile, "package schedule\nfunc invalid(")
	if _, err := process.Control(base, "upgrade", ""); err == nil {
		t.Fatal("编译错误不应切换版本")
	}
	if snapshot, err := process.Control(base, "status", process.Schedule); err != nil || snapshot.Processes[0].PID != oldPID || !snapshot.Processes[0].Ready {
		t.Fatal("编译失败后旧版中断", snapshot, err)
	}
	writeDiscoveryFixture(t, base, newFile, `package schedule
import("context";"os";"github.com/zhuhanxin0308/thinkgo/v3/schedule")
type Added struct{schedule.Task}
func(j *Added)Configure(){j.Name="admin.added";j.EverySeconds(1)}
func(j *Added)Execute(ctx context.Context)error{return os.WriteFile("added",nil,0600)}
`)
	if out, err := cmd(exe, "process:upgrade").CombinedOutput(); err != nil || !strings.Contains(string(out), "http") {
		t.Fatalf("未提示保留 HTTP %v %s", err, out)
	}
	until := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(base, "added")); err == nil {
			break
		}
		if time.Now().After(until) {
			t.Fatal("新版未执行新增任务")
		}
		time.Sleep(100 * time.Millisecond)
	}
	upgraded, err := process.Control(base, "status", "")
	if err != nil || len(upgraded.Processes) != 2 || upgraded.Processes[0].PID != httpPID || !upgraded.Processes[0].Ready || upgraded.Processes[1].PID == oldPID || upgraded.Processes[1].BuildID == "" || upgraded.Processes[1].BuildID == reply.Processes[1].BuildID {
		t.Fatal("升级状态错误", upgraded, err)
	}
	if _, err := process.Control(base, "reload", ""); err != nil {
		t.Fatal(err)
	}
	if snapshot, err := process.Control(base, "status", process.Schedule); err != nil || snapshot.Processes[0].PID != upgraded.Processes[1].PID {
		t.Fatal("读取配置时意外退回旧程序", snapshot, err)
	}
	writeDiscoveryFixture(t, base, "config/process.json", `{"schedule":{"mode":"cluster"}}`)
	if _, err := process.Control(base, "reload", ""); err == nil {
		t.Fatal("接受了缺少协调命名空间的配置")
	}
	for _, tc := range []struct {
		config string
		want   int
	}{
		{`{"schedule":{"enabled":false}}`, 1},
		{`{"schedule":{"enabled":"auto"}}`, 2},
	} {
		writeDiscoveryFixture(t, base, "config/process.json", tc.config)
		if _, err := process.Control(base, "reload", ""); err != nil {
			t.Fatal(err)
		}
		after, err := process.Control(base, "status", "")
		if err != nil || len(after.Processes) != tc.want || after.Processes[0].PID != httpPID {
			t.Fatal("切换组件后状态有误", after, err)
		}
	}
	if err := os.Remove(filepath.Join(base, "tick")); err != nil {
		t.Fatal(err)
	}
	limit := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(base, "tick")); err == nil {
			break
		}
		if time.Now().After(limit) {
			t.Fatal("重新启用后调度器未就绪")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if out, err := cmd(exe, "process:drain", "http").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	deadline = time.Now().Add(10 * time.Second)
	for {
		status, err := process.Control(base, "status", "http")
		if err != nil {
			t.Fatal(err)
		}
		if status.Processes[0].State == "stopped" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("HTTP 排空后未停机", status)
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, args := range [][]string{{"process:status", "--json"}, {"process:logs", "schedule:work"}, {"process:restart", "schedule:work"}, {"process:stop"}} {
		out, err := cmd(append([]string{exe}, args...)...).CombinedOutput()
		if err != nil || len(out) == 0 {
			t.Fatalf("控制失败 %v: %v %s", args, err, out)
		}
		if args[0] == "process:status" && !strings.Contains(string(out), "schedule:work") {
			t.Fatal(string(out))
		}
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("未及时退出")
	}
}
