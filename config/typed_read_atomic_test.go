package config

import (
	"runtime"
	"sync"
	"testing"
)

// TestTypedReadsUseOneSnapshot 在存在与缺失之间切换；两种配置均不应产生零值。
func TestTypedReadsUseOneSnapshot(t *testing.T) {
	shared, populated := NewConfig(), NewConfig()
	if err := populated.Set("feature", map[string]any{"enabled": true, "quota": 7}); err != nil {
		t.Fatal(err)
	}
	var writers sync.WaitGroup
	stop := make(chan struct{})
	writers.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				shared.ReplaceWithSnapshot(populated)
				runtime.Gosched()
				shared.ReplaceWithSnapshot(nil)
				runtime.Gosched()
			}
		}
	})
	defer func() { close(stop); writers.Wait() }()
	for range 10000 {
		if !shared.GetBool("feature.enabled", true) {
			t.Fatal("布尔读取同时使用了存在和缺失两种快照")
		}
		if value := shared.GetInt("feature.quota", 9); value != 7 && value != 9 {
			t.Fatalf("整数 %d 不属于任何配置快照", value)
		}
	}
}

func TestTypedReadDefaultsAndExplicitNil(t *testing.T) {
	cfg := NewConfig()
	if cfg.GetBool("", true) != true || cfg.GetInt("", 9) != 9 {
		t.Fatal("空配置根应使用默认值")
	}
	if err := cfg.Set("explicit", nil); err != nil {
		t.Fatal(err)
	}
	if cfg.GetBool("explicit", true) || cfg.GetInt("explicit", 7) != 0 {
		t.Fatal("显式 nil 的布尔和整数应使用对应零值")
	}
	if _, err := cfg.GetIntStrict(""); err == nil {
		t.Fatal("非空配置根不能转换为整数")
	}
}
