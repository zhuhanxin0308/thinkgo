package command

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
)

func TestProcessDiscovery(t *testing.T) {
	base := prepareStaticProjectCommands(t)
	writeDiscoveryFixture(t, base, "app/index/schedule/daily.go", `package schedule
import ("context"; "github.com/zhuhanxin0308/thinkgo/v3/schedule")
type Daily struct{schedule.Task}
func(s *Daily)Configure(){s.Name="daily";s.Cron="0 1 * * *"}
func(s *Daily)Execute(context.Context)error{return nil}
type NotAJob struct{}
`)
	writeDiscoveryFixture(t, base, "app/admin/queue/email.go", `package queue
import ("context"; "github.com/zhuhanxin0308/thinkgo/v3/queue")
type Email struct{queue.Consumer}
func(c *Email)Configure(){c.Name="email"}
func(c *Email)Handle(context.Context,queue.Task)error{return nil}`)
	writeDiscoveryFixture(t, base, "app/index/process/sidecar.go", `package process
import "github.com/zhuhanxin0308/thinkgo/v3/process"
type Sidecar struct{process.External}
func(c *Sidecar)Configure(){c.Name="sidecar";c.Command=[]string{"example"}}`)
	app := &framework.App{BasePath: base, ApplicationPath: filepath.Join(base, "app")}
	if err := RefreshControllerDiscovery(app); err != nil {
		t.Fatal(err)
	}
	text := readGeneratedDiscoverySource(t, base, projectCommandDiscoveryPath)
	for _, match := range []string{"worker.Schedules(", "worker.Consumers(", "worker.External(", ".Daily{}", ".Email{}", ".Sidecar{}"} {
		if !strings.Contains(text, match) {
			t.Fatalf("缺少 %s %s", match, text)
		}
	}
	if strings.Contains(text, "NotAJob") {
		t.Fatal("辅助类型被误注册")
	}
	if err := os.Remove(filepath.Join(base, "app/index/schedule/daily.go")); err != nil {
		t.Fatal(err)
	}
	if err := CheckControllerDiscovery(app); err == nil {
		t.Fatal("删除任务后未检测到清单已过期")
	}
	if err := RefreshControllerDiscovery(app); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(readGeneratedDiscoverySource(t, base, projectCommandDiscoveryPath), "worker.Schedules(") {
		t.Fatal("已移除的任务残留")
	}
}
