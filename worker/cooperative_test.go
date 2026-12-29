package worker

import (
	"context"
	"github.com/zhuhanxin0308/thinkgo/v3/console"
	"github.com/zhuhanxin0308/thinkgo/v3/process"
	"github.com/zhuhanxin0308/thinkgo/v3/testkit"
	"testing"
)

type participant struct {
	customWorker
	history   []string
	activated chan struct{}
}

func (p *participant) Lifecycle(ctx context.Context) (process.Lifecycle, error) {
	if App(ctx) == nil {
		return process.Lifecycle{}, context.Canceled
	}
	step := func(name string) func() error {
		return func() error {
			p.history = append(p.history, name)
			if name == "接管" {
				close(p.activated)
			}
			return nil
		}
	}
	return process.Lifecycle{Check: func(context.Context) error { return nil }, Activate: step("接管"), Pause: step("暂停"), Drain: step("排空")}, nil
}
func TestOptInHandoff(t *testing.T) {
	p := &participant{customWorker: customWorker{enabled: true}}
	c := Service(InService("index", p))
	c.SetApp(testkit.New(t, testkit.Options{}).App())
	spec, err := c.Process(process.Config{}, "think")
	if err != nil || !spec.Handoff {
		t.Fatal(spec, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// 让就绪检查通过，接管后再取消。
	ready := make(chan struct{})
	p.activated = ready
	go func() {
		select {
		case <-ready:
			cancel()
		case <-ctx.Done():
		}
	}()
	if err = c.Execute(console.NewInputContext(ctx), nil); err != nil {
		t.Fatal(err)
	}
	if len(p.history) != 3 || p.history[0] != "接管" || p.history[1] != "暂停" || p.history[2] != "排空" {
		t.Fatal(p.history)
	}
	plain, err := Service(&customWorker{enabled: true}).Process(process.Config{}, "think")
	if err != nil || plain.Handoff {
		t.Fatal("未接入协议的 Worker 不应允许覆盖", plain, err)
	}
}
