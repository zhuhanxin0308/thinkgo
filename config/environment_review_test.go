package config

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

type reviewEnvironmentAny interface{}

// TestEnvironmentReviewNamedInterface 保证命名的空接口与 any 具有相同的数字精度。
func TestEnvironmentReviewNamedInterface(t *testing.T) {
	cfg := NewConfig()
	if err := cfg.Set("rules", []reviewEnvironmentAny{}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ApplyEnvironment(environmentStub{"RULES": `[9007199254740993,1e309,{"quota":0.125}]`}); err != nil {
		t.Fatal(err)
	}
	want := []reviewEnvironmentAny{json.Number("9007199254740993"), json.Number("1e309"), map[string]any{"quota": json.Number("0.125")}}
	if got := cfg.Get("rules"); !reflect.DeepEqual(got, want) {
		t.Fatalf("命名接口丢失精度: %#v，期望 %#v", got, want)
	}
}

type reviewEnvironmentLeaf struct {
	Policy [2]int `json:"policy"`
}

type ReviewEnvironmentMiddle struct{ reviewEnvironmentLeaf }
type ReviewEnvironmentLeft struct{ ReviewEnvironmentMiddle }
type ReviewEnvironmentRight struct{ ReviewEnvironmentMiddle }

type reviewEnvironmentDiamond struct {
	ReviewEnvironmentLeft
	ReviewEnvironmentRight
	Policy *int `json:"POLICY"`
}

// TestEnvironmentDiamondFieldValues 用类型可区分的值验证菱形字段的实际落点。
func TestEnvironmentDiamondFieldValues(t *testing.T) {
	for _, raw := range []string{`[{"policy":[3,4]}]`, `[{"policy":7}]`, `[{"POLICY":7}]`, `[{"POLICY":[3,4]}]`} {
		var expected []reviewEnvironmentDiamond
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.DisallowUnknownFields()
		nativeErr := decoder.Decode(&expected)
		cfg := NewConfig()
		if err := cfg.Set("rules", []reviewEnvironmentDiamond{}); err != nil {
			t.Fatal(err)
		}
		err := cfg.ApplyEnvironment(environmentStub{"RULES": raw})
		if (err == nil) != (nativeErr == nil) || err == nil && !reflect.DeepEqual(cfg.Get("rules"), expected) {
			t.Errorf("输入 %s 的字段选择出现差异: %v", raw, err)
		}
	}
}

// TestEnvironmentDiamondNullFollowsSelectedType 区分深层数组与外层可空指针，防止静默丢弃 null。
func TestEnvironmentDiamondNullFollowsSelectedType(t *testing.T) {
	cfg := NewConfig()
	if err := cfg.Set("rules", []reviewEnvironmentDiamond{}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ApplyEnvironment(environmentStub{"RULES": `[{"policy":null}]`}); !errors.Is(err, ErrConfigEnvironmentType) {
		t.Fatalf("深层数组不能接收 null: %v", err)
	}
	if err := cfg.ApplyEnvironment(environmentStub{"RULES": `[{"POLICY":null}]`}); err != nil {
		t.Fatalf("可空的外层指针应接收 null: %v", err)
	}
}

type reviewEnvironmentDirectLeft struct{ reviewEnvironmentLeaf }
type reviewEnvironmentDirectRight struct{ reviewEnvironmentLeaf }

type reviewEnvironmentDirectDiamond struct {
	reviewEnvironmentDirectLeft
	reviewEnvironmentDirectRight
	Policy *int `json:"POLICY"`
}

// TestEnvironmentDiamondAmbiguityFallsBack 验证直接重复嵌入的字段消歧后可匹配外层指针。
func TestEnvironmentDiamondAmbiguityFallsBack(t *testing.T) {
	cfg := NewConfig()
	if err := cfg.Set("rules", []reviewEnvironmentDirectDiamond{}); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`[{"policy":7}]`, `[{"policy":null}]`} {
		var expected []reviewEnvironmentDirectDiamond
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&expected); err != nil {
			t.Fatal(err)
		}
		if err := cfg.ApplyEnvironment(environmentStub{"RULES": raw}); err != nil {
			t.Fatalf("可空指针应接收 %s: %v", raw, err)
		}
		if got := cfg.Get("rules"); !reflect.DeepEqual(got, expected) {
			t.Fatalf("字段选择不同于标准库: %#v，期望 %#v", got, expected)
		}
	}
}
