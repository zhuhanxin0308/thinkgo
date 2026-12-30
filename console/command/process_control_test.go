package command

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/console"
	"github.com/zhuhanxin0308/thinkgo/v3/process"
	"github.com/zhuhanxin0308/thinkgo/v3/worker"
)

type cliFixture struct{ process.External }

func (f *cliFixture) Configure() {
	exe, err := os.Executable()
	if err != nil {
		panic(err)
	}
	f.Name = "foreground"
	f.Managed = true
	f.Command = []string{exe, "-test.run=^TestConsoleProcessChild$"}
	f.Env = map[string]string{"THINKGO_CONSOLE_FIXTURE": "yes"}
}
func TestConsoleProcessChild(t *testing.T) {
	if os.Getenv("THINKGO_CONSOLE_FIXTURE") != "yes" {
		return
	}
	fmt.Println("online")
	_, _ = io.Copy(io.Discard, os.Stdin)
}
func TestConsoleProcessControl(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ctx = WithProcesses(ctx, []console.ICommand{worker.External(&cliFixture{})})
	app := &framework.App{BasePath: root}
	execute := func(action string, args ...string) (string, error) {
		var out bytes.Buffer
		c := &ProcessControl{Action: action}
		c.Configure()
		c.SetApp(app)
		input := console.NewInputContext(ctx, args...)
		if err := input.Parse(c.GetArgumentDefinitions(), c.GetOptionDefinitions()); err != nil {
			return "", err
		}
		err := c.Execute(input, console.NewOutputWithWriters(&out, &out, false))
		return out.String(), err
	}
	if _, err := execute("status"); err == nil {
		t.Fatal("未运行时应当报错")
	}
	done := make(chan error, 1)
	go func() { _, err := execute("start"); done <- err }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for {
		raw, err := execute("status", "--json")
		var reply process.Reply
		if err == nil && json.Unmarshal([]byte(raw), &reply) == nil && len(reply.Processes) == 1 && reply.Processes[0].Ready {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("未收到就绪状态", raw, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if raw, err := execute("status"); err != nil || !strings.Contains(raw, "foreground") {
		t.Fatal(raw, err)
	}
	if raw, err := execute("logs", "foreground"); err != nil || !strings.Contains(raw, "pid=") {
		t.Fatal(raw, err)
	}
	if _, err := execute("drain", "foreground"); err == nil {
		t.Fatal("接受了无排空能力的外部进程")
	}
	if _, err := execute("reload"); err != nil {
		t.Fatal(err)
	}
	if _, err := execute("stop"); err != nil {
		t.Fatal(err)
	}
}
