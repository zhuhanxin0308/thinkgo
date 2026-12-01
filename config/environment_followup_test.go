package config

import (
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

type featureMode string
type featureEnabled bool

// TestEnvironmentMissesKeepLookupOrder 验证无覆盖回调只按冻结的键名及标准别名查询一次。
func TestEnvironmentMissesKeepLookupOrder(t *testing.T) {
	cfg := NewConfig()
	for _, path := range []string{"feature.rules", "app.app_env", "cache.prefix"} {
		if err := cfg.Set(path, "default"); err != nil {
			t.Fatal(err)
		}
	}
	var names []string
	err := cfg.ApplyEnvironment(environmentLookupFunc(func(name string) (string, bool) {
		names = append(names, name)
		if len(names) == 1 {
			if err := cfg.Set("new.mode", "during lookup"); err != nil {
				t.Fatal(err)
			}
		}
		return "", false
	}))
	want := []string{"APP_APP_ENV", "APP_ENV", "CACHE_PREFIX", "FEATURE_RULES"}
	if err != nil || !slices.Equal(names, want) || cfg.Get("new.mode") != "during lookup" {
		t.Fatalf("无覆盖不应重查或覆盖并发写入: 查询=%v err=%v", names, err)
	}
}

func TestEnvironmentKeepsNamedStringsAndBooleans(t *testing.T) {
	for _, tc := range []struct {
		text string
		want featureEnabled
	}{{"true", true}, {"1", true}, {" ON ", true}, {"false", false}, {"0", false}, {"Off", false}} {
		cfg := NewConfig()
		if err := cfg.Set("feature.mode", featureMode("compact")); err != nil {
			t.Fatal(err)
		}
		if err := cfg.Set("feature.enabled", !tc.want); err != nil {
			t.Fatal(err)
		}
		for _, mode := range []string{" expanded ", ""} {
			err := cfg.ApplyEnvironment(environmentStub{"FEATURE_MODE": mode, "FEATURE_ENABLED": tc.text})
			if err != nil || cfg.Get("feature.mode") != featureMode(mode) || cfg.Get("feature.enabled") != tc.want {
				t.Fatalf("具名配置未按声明类型覆盖: mode=%q enabled=%q err=%v", mode, tc.text, err)
			}
		}
		if err := cfg.Set("app.first", "original"); err != nil {
			t.Fatal(err)
		}
		const invalid = "private-invalid-bool"
		err := cfg.ApplyEnvironment(environmentStub{"APP_FIRST": "updated", "FEATURE_ENABLED": invalid})
		var detail *ConfigEnvironmentValueError
		if !errors.As(err, &detail) || detail.EnvironmentName != "FEATURE_ENABLED" || detail.Path != "feature.enabled" || detail.Expected != reflect.TypeFor[featureEnabled]().String() || strings.Contains(err.Error(), invalid) || cfg.Get("app.first") != "original" {
			t.Fatalf("非法具名布尔值应以脱敏错误回滚批次: %v", err)
		}
	}
}

// BenchmarkEnvironmentUnchangedCollection 比较无覆盖和单项覆盖时无关列表对分配的影响。
func BenchmarkEnvironmentUnchangedCollection(b *testing.B) {
	for _, size := range []int{128, 8192} {
		for _, name := range []string{"无覆盖", "单项覆盖"} {
			b.Run(name+"/"+strconv.Itoa(size), func(b *testing.B) {
				cfg := NewConfig()
				if err := cfg.Set("rules", make([]int, size)); err != nil {
					b.Fatal(err)
				}
				if err := cfg.Set("app.name", "old"); err != nil {
					b.Fatal(err)
				}
				source := environmentStub{}
				if name == "单项覆盖" {
					source["APP_NAME"] = "new"
				}
				b.ReportAllocs()
				for b.Loop() {
					if err := cfg.ApplyEnvironment(source); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
