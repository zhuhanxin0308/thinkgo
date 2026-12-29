package command

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/release"
	"github.com/zhuhanxin0308/thinkgo/v3/process"
)

// 在独立目录发布两个真实运行时，启动前破坏源码以确认生产路径完全不依赖现场编译。
func TestSignedDeploymentLifecycle(t *testing.T) {
	if testing.Short() {
		t.Skip("需要编译两个独立运行时")
	}
	const module = "example.com/release" // 临时测试项目。
	root := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	sources, err := projectSources(module)
	if err != nil {
		t.Fatal(err)
	}
	for path, data := range sources {
		writeDiscoveryFixture(t, root, path, string(data))
	}
	writeDiscoveryModuleFixture(t, root, module)
	cli := filepath.Join(root, "bin", release.Filename())
	bootstrap := exec.CommandContext(ctx, "go", "build", "-mod=mod", "-o", cli, "./cmd/think")
	bootstrap.Dir = root
	bootstrap.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
	if out, e := bootstrap.CombinedOutput(); e != nil {
		t.Fatal(e, string(out))
	}
	const source = "app/index/schedule/check.go" // 运行时版本标志。
	build := func(tag string) workerBuild {
		writeDiscoveryFixture(t, root, source, fmt.Sprintf(`package schedule
import("os";"context";"github.com/zhuhanxin0308/thinkgo/v3/schedule")
type Check struct{schedule.Task}
func(j *Check)Configure(){j.Name="test.clock";j.EverySeconds(1)}
func(j *Check)Execute(ctx context.Context)error{return os.WriteFile(%q,[]byte(os.Getenv("EXAMPLE_ALLOWED")+"/"+os.Getenv("EXAMPLE_DENIED")),0600)}
`, tag))
		b, e := compileWorkers(ctx, root, t.TempDir())
		if e != nil {
			t.Fatal(e)
		}
		return b
	}
	a, b := build("one"), build("two")
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	stage := func(slot string, v workerBuild, valid bool) {
		path := filepath.Join(root, "runtime", "thinkgo", slot, release.Filename())
		if e := os.MkdirAll(filepath.Dir(path), 0700); e != nil {
			t.Fatal(e)
		}
		data, e := os.ReadFile(v.path)
		if e != nil {
			t.Fatal(e)
		}
		if e = os.WriteFile(path, data, 0700); e != nil {
			t.Fatal(e)
		}
		digest, e := hex.DecodeString(v.id)
		if e != nil {
			t.Fatal(e)
		}
		sig := ed25519.Sign(key, digest)
		if !valid {
			sig[0] ^= 1
		}
		if e = os.WriteFile(path+".sig", sig, 0600); e != nil {
			t.Fatal(e)
		}
	}
	stage(release.Current, a, true)
	writeDiscoveryFixture(t, root, source, "package schedule\nfunc broken(")
	writeDiscoveryFixture(t, root, "config/process.json", `{"production":true,"defaults":{"observation_ms":400},"processes":{"schedule:work":{"inherit_env":["EXAMPLE_ALLOWED"]}}}`)
	cmd := func(args ...string) *exec.Cmd {
		c := exec.CommandContext(ctx, cli, args...)
		c.Dir = root
		c.Env = append(os.Environ(), release.KeyEnv+"="+base64.StdEncoding.EncodeToString(pub), "EXAMPLE_ALLOWED=ok", "EXAMPLE_DENIED=hidden")
		return c
	}
	if out, e := cmd("help", process.Schedule).CombinedOutput(); e != nil || !bytes.Contains(out, []byte(process.Schedule)) {
		t.Fatalf("独立命令仍依赖源码发现 %v %s", e, out)
	}
	var log bytes.Buffer
	run := cmd("process:start")
	run.Stdout, run.Stderr = &log, &log
	if e := run.Start(); e != nil {
		t.Fatal(e)
	}
	done := make(chan error, 1)
	go func() { done <- run.Wait(); close(done) }()
	defer func() {
		_, _ = process.Control(root, "stop", "")
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			cancel()
			<-done
			t.Error("未退出")
		}
		if t.Failed() {
			t.Log(log.String())
		}
	}()
	wait := func(tag string, v workerBuild) {
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			select {
			case err := <-done:
				t.Fatal("提前退出", err)
			default:
			}
			resp, e := process.Control(root, "status", process.Schedule)
			data, readErr := os.ReadFile(filepath.Join(root, tag))
			if e == nil && len(resp.Processes) == 1 && resp.Processes[0].Ready && resp.Processes[0].BuildID == v.id && readErr == nil && string(data) == "ok/" {
				return
			}
			time.Sleep(time.Millisecond * 100)
		}
		t.Fatal("版本或环境隔离未生效", tag)
	}
	wait("one", a)
	stage(release.Previous, a, true)
	stage(release.Current, b, false)
	if _, err = process.Control(root, "upgrade", ""); err == nil {
		t.Fatal("签名损坏仍可升级")
	}
	wait("one", a)
	stage(release.Current, b, true)
	if out, err := cmd("process:upgrade").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	wait("two", b)
	if err = os.Remove(filepath.Join(root, "one")); err != nil {
		t.Fatal(err)
	}
	if out, err := cmd("process:rollback").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	wait("one", a)
	entries, err := os.ReadDir(filepath.Join(root, "runtime", "log", "process"))
	if err != nil {
		t.Fatal(err)
	}
	var audit []byte
	for _, entry := range entries {
		data, _ := os.ReadFile(filepath.Join(root, "runtime", "log", "process", entry.Name()))
		audit = append(audit, data...)
	}
	if !bytes.Contains(audit, []byte("rollback")) || bytes.Contains(audit, []byte("hidden")) {
		t.Fatal("缺少回滚审计或包含环境值")
	}
}
