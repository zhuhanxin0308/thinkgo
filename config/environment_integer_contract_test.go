package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestEnvironmentIntegerPrototypeUsesExactValue 验证数学上相同的整数声明具有相同覆盖规则。
func TestEnvironmentIntegerPrototypeUsesExactValue(t *testing.T) {
	for _, prototype := range []json.Number{"10", "10.0", "1e3", "100e-2", "9223372036854775808", "1e1000001"} {
		t.Run(prototype.String(), func(t *testing.T) {
			configuration := NewConfig()
			if err := configuration.Set("feature.limit", prototype); err != nil {
				t.Fatal(err)
			}
			if err := configuration.Set("app.debug", false); err != nil {
				t.Fatal(err)
			}
			err := configuration.ApplyEnvironment(environmentStub{"APP_DEBUG": "true", "FEATURE_LIMIT": "1.5"})
			if !errors.Is(err, ErrConfigEnvironmentType) {
				t.Fatalf("整数原型必须拒绝小数覆盖: %v", err)
			}
			if configuration.Get("feature.limit") != prototype || configuration.GetBool("app.debug") {
				t.Fatal("整数类型错误必须原子回滚全部覆盖")
			}
		})
	}
}

// TestEnvironmentIntegerOverrideAcceptsEquivalentNotation 验证整数覆盖支持精确指数和小数记法。
func TestEnvironmentIntegerOverrideAcceptsEquivalentNotation(t *testing.T) {
	for _, raw := range []string{"20", "20.0", "2e1", "200e-1"} {
		t.Run(raw, func(t *testing.T) {
			configuration := NewConfig()
			if err := configuration.Set("feature.limit", json.Number("10")); err != nil {
				t.Fatal(err)
			}
			if err := configuration.ApplyEnvironment(environmentStub{"FEATURE_LIMIT": raw}); err != nil {
				t.Fatal(err)
			}
			if value, err := configuration.GetIntStrict("feature.limit"); err != nil || value != 20 {
				t.Fatalf("覆盖后的整数不可读取: value=%d err=%v", value, err)
			}
		})
	}
}

// TestEnvironmentIntegerRangeAndFractionalPrototype 验证范围错误不会退化为浮点配置。
func TestEnvironmentIntegerRangeAndFractionalPrototype(t *testing.T) {
	limit := configEnvironmentBinding{path: "feature.limit", key: "limit"}
	for _, raw := range []string{"9223372036854775808", "-9223372036854775809", "1e100", "1e-1"} {
		if _, err := limit.parseNumber(raw, json.Number("1e3")); !errors.Is(err, ErrConfigEnvironmentType) {
			t.Errorf("整数覆盖 %q 应被拒绝: %v", raw, err)
		}
	}
	ratio := configEnvironmentBinding{path: "feature.ratio", key: "ratio"}
	for _, prototype := range []json.Number{"1.25", "1e-1"} {
		if actual, err := ratio.parseNumber("2.5", prototype); err != nil || actual != "2.5" {
			t.Errorf("小数原型不应丢失小数覆盖能力: value=%s err=%v", actual, err)
		}
	}
	if _, err := ratio.parseNumber("1.5", json.Number("1e-1000001")); !errors.Is(err, ErrConfigEnvironmentType) {
		t.Errorf("超出精确解析范围的原型必须明确报错，不能假定为小数: %v", err)
	}
}

// TestEnvironmentNumberDoesNotPublishUnparseablePrototype 验证一次覆盖不能使后续合法覆盖永久失败。
func TestEnvironmentNumberDoesNotPublishUnparseablePrototype(t *testing.T) {
	configuration := NewConfig()
	const original = json.Number("1.25")
	if err := configuration.Set("feature.ratio", original); err != nil {
		t.Fatal(err)
	}
	if err := configuration.ApplyEnvironment(environmentStub{"FEATURE_RATIO": "1e1000001"}); !errors.Is(err, ErrConfigEnvironmentType) {
		t.Fatalf("无法精确解析的新值应在发布前被拒绝: %v", err)
	}
	if configuration.Get("feature.ratio") != original {
		t.Fatal("失败覆盖不得更换数值原型")
	}
	if err := configuration.ApplyEnvironment(environmentStub{"FEATURE_RATIO": "2.5"}); err != nil {
		t.Fatalf("失败后必须还能接受后续合法覆盖: %v", err)
	}
	if actual := configuration.Get("feature.ratio"); actual != json.Number("2.5") {
		t.Fatalf("后续覆盖结果错误: %#v", actual)
	}
}

// 已声明的采样率可从整值改为小数；同名业务键仍按自己的整数声明校验。
func TestEnvironmentTelemetrySamplingRatioPreservesFractionalOverrides(t *testing.T) {
	for _, initial := range []json.Number{"1", "1.0", "1e0", "0", "0.5"} {
		t.Run(initial.String(), func(t *testing.T) {
			cfg := NewConfig()
			if err := cfg.Set("telemetry.sample_ratio", initial); err != nil {
				t.Fatal(err)
			}
			for _, ratio := range []string{"1", "1.25e-1"} {
				if err := cfg.ApplyEnvironment(environmentStub{"TELEMETRY_SAMPLE_RATIO": ratio}); err != nil {
					t.Fatal(err)
				}
				if got := cfg.Get("telemetry.sample_ratio"); got != json.Number(ratio) {
					t.Fatalf("未保留采样率数值的原始写法：%#v", got)
				}
			}
			if err := cfg.Set("tenant.sample_ratio", json.Number("1")); err != nil {
				t.Fatal(err)
			}
			err := cfg.ApplyEnvironment(environmentStub{"TELEMETRY_SAMPLE_RATIO": "0.5", "TENANT_SAMPLE_RATIO": "0.5"})
			if !errors.Is(err, ErrConfigEnvironmentType) || cfg.Get("telemetry.sample_ratio") != json.Number("1.25e-1") {
				t.Fatalf("业务整数字段应阻止整批覆盖：%v", err)
			}
		})
	}
}

func TestEnvironmentSamplingRatioRequiresDeclaredPathSegments(t *testing.T) {
	cfg := NewConfig()
	source := environmentStub{"TELEMETRY_SAMPLE_RATIO": "0.5"}
	if err := cfg.ApplyEnvironment(source); err != nil || cfg.Has("telemetry.sample_ratio") {
		t.Fatalf("环境不应创建未声明的采样率：%v", err)
	}
	file := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(file, []byte(`{"telemetry.sample_ratio":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(file, ""); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ApplyEnvironment(source); !errors.Is(err, ErrConfigEnvironmentType) || cfg.GetMap("")["telemetry.sample_ratio"] != json.Number("1") {
		t.Fatalf("含字面点号的单个整数键应保留自己的覆盖规则：%v", err)
	}
}
