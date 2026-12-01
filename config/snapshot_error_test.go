package config_test

import (
	"errors"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/config"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/snapshot"
)

// 外部调用方可以区分节点耗尽与无法隔离的资源，两种失败都应保留旧配置。
func TestSetRejectsOversizedImmutableBranches(t *testing.T) {
	// 数组成员占满当前节点预算，外层仍需一个节点；错误断言只使用配置包的公共契约。
	type large [snapshot.MaxNodes]byte
	cfg := config.NewConfig()
	if err := cfg.Set("setting", "stable"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		value any
		limit bool
	}{
		{struct{ hidden large }{}, true},
		{map[large]int{{}: 1}, true},
		{struct{ hidden []byte }{[]byte{1}}, false},
	} {
		err := cfg.Set("setting", tc.value)
		if !errors.Is(err, config.ErrConfigUnsupportedValue) || errors.Is(err, config.ErrConfigSnapshotNodeLimit) != tc.limit {
			t.Errorf("%T 的公开错误分类错误: %v", tc.value, err)
		}
		if got := cfg.GetString("setting"); got != "stable" {
			t.Errorf("%T 校验失败却修改了旧配置: %q", tc.value, got)
		}
	}
}
