package worker

import (
	"github.com/zhuhanxin0308/thinkgo/v3/testkit"
	"testing"
)

func TestScopeRequiresRealOwner(t *testing.T) {
	app := testkit.New(t, testkit.Options{}).App()
	for _, c := range []*Command{Schedules(InSchedule("missing", &sampleJob{})), Consumers(InConsumer("missing", &exampleConsumer{})), Service(InService("missing", &customWorker{enabled: true}))} {
		c.Configure()
		c.SetApp(app)
		if err := c.bindApplications(); err == nil {
			t.Fatal("不存在的应用不应回退到默认应用")
		}
	}
	c := Service(InService("index", &customWorker{enabled: true}))
	c.Configure()
	c.SetApp(app)
	if !c.RequiresDatabase() {
		t.Fatal("丢失数据库初始化要求")
	}
	if err := c.bindApplications(); err != nil {
		t.Fatal(err)
	}
	if err := c.custom.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
}
