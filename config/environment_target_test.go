package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type environmentCode int16
type environmentPair [2]int

type environmentRule struct {
	Enabled bool    `json:"active"`
	Quota   any     `json:"quota"`
	Fixed   uint64  `json:"fixed"`
	Rate    float64 `json:"rate"`
	Limits  environmentPair
}

type environmentCustom int
type environmentTextCode int

// UnmarshalText 保留原始位数，允许调用者自行定义整数底层类型的文本表示。
func (code *environmentTextCode) UnmarshalText(raw []byte) error {
	*code = environmentTextCode(len(raw))
	return nil
}

// UnmarshalJSON 为自定义类型保留业务明确赋予 null 的含义。
func (value *environmentCustom) UnmarshalJSON([]byte) error {
	*value = 17
	return nil
}

type EnvironmentEmbeddedFields struct {
	Limit [2]int `json:"policy"`
}

type environmentNestedFields struct {
	EnvironmentEmbeddedFields
	Other bool `json:"POLICY"`
}

func TestEnvironmentMatchesEmbeddedAndTaggedStructFields(t *testing.T) {
	for _, test := range []struct {
		raw     string
		wantErr bool
	}{
		{`[{"policy":[1]}]`, true},
		{`[{"policy":[1,2]}]`, false},
		{`[{"PoLiCy":[1]}]`, true},
		{`[{"POLICY":false}]`, false},
		{`[{"POLICY":null}]`, true},
		{`[{"unknown":true}]`, true},
	} {
		cfg := NewConfig()
		if err := cfg.Set("rules", []environmentNestedFields{}); err != nil {
			t.Fatal(err)
		}
		err := cfg.ApplyEnvironment(environmentStub{"RULES": test.raw})
		if errors.Is(err, ErrConfigEnvironmentType) != test.wantErr {
			t.Errorf("嵌入字段映射 %s 的结果错误: %v", test.raw, err)
		}
	}
	// 大小写候选跨嵌入层级时跟随当前标准库的字段选择。
	for _, raw := range []string{`[{"PoLiCy":[1,2]}]`, `[{"PoLiCy":false}]`} {
		var native []environmentNestedFields
		nativeErr := json.Unmarshal([]byte(raw), &native)
		cfg := NewConfig()
		if err := cfg.Set("rules", []environmentNestedFields{}); err != nil {
			t.Fatal(err)
		}
		err := cfg.ApplyEnvironment(environmentStub{"RULES": raw})
		if (err == nil) != (nativeErr == nil) || err == nil && !reflect.DeepEqual(cfg.Get("rules"), native) {
			t.Fatalf("大小写候选与标准库不一致: %s %v %v", raw, err, nativeErr)
		}
	}
}

func TestEnvironmentRejectsLossyCollectionConversions(t *testing.T) {
	for _, test := range []struct {
		name      string
		prototype any
		raw       string
	}{
		{"整数键别名", map[environmentCode]string{}, `{"01":"secret","1":"last"}`},
		{"整数键逆序", map[int]string{}, `{"1":"last","+1":"secret"}`},
		{"嵌套无符号键", []map[uint8]int{}, `[{"00":1,"0":2}]`},
		{"整数键溢出", map[uint8]int{}, `{"256":1}`},
		{"过短数组", environmentPair{}, `[5]`},
		{"过长数组", environmentPair{}, `[5,6,7]`},
		{"空数组", environmentPair{}, `[]`},
		{"嵌套数组", []environmentRule{}, `[{"limits":[1]}]`},
		{"映射标量为空", map[string]int{}, `{"secret":null}`},
		{"切片标量为空", []string{}, `[null]`},
		{"等长数组标量为空", environmentPair{}, `[5,null]`},
		{"结构体标量为空", []environmentRule{}, `[{"ACTIVE":null}]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := NewConfig()
			if err := cfg.Set("batch", false); err != nil {
				t.Fatal(err)
			}
			if err := cfg.Set("rules", test.prototype); err != nil {
				t.Fatal(err)
			}
			before := cfg.GetMap("")
			err := cfg.ApplyEnvironment(environmentStub{"BATCH": "true", "RULES": test.raw})
			var detail *ConfigEnvironmentValueError
			if !errors.As(err, &detail) || detail.EnvironmentName != "RULES" || strings.Contains(err.Error(), "secret") {
				t.Fatalf("应返回包含变量名的脱敏类型错误: %v", err)
			}
			if !reflect.DeepEqual(before, cfg.GetMap("")) {
				t.Fatal("无损转换失败时应保留整批旧值")
			}
		})
	}
}

func TestEnvironmentKeepsTypedCollectionValues(t *testing.T) {
	const maximum = "18446744073709551615"
	for _, test := range []struct {
		prototype any
		raw       string
		want      any
	}{
		{[]map[string]any{}, `[{"id":9007199254740993,"rate":0.125}]`, []map[string]any{{"id": json.Number("9007199254740993"), "rate": json.Number("0.125")}}},
		{[1]environmentRule{}, `[{"quota":` + maximum + `,"fixed":` + maximum + `,"rate":0.125,"limits":[1,2]}]`, [1]environmentRule{{Quota: json.Number(maximum), Fixed: ^uint64(0), Rate: 0.125, Limits: environmentPair{1, 2}}}},
		{map[environmentCode]int{}, `{"01":0,"-2":2}`, map[environmentCode]int{1: 0, -2: 2}},
		{map[string]int{}, `{"01":0,"1":0}`, map[string]int{"01": 0, "1": 0}},
		{[0]int{}, `[]`, [0]int{}},
		{[]*int{}, `[null]`, []*int{nil}},
		{[]map[string]int{}, `[null,{}]`, []map[string]int{nil, {}}},
		{[]int{}, `null`, []int(nil)},
		{[]environmentCustom{}, `[null]`, []environmentCustom{17}},
		{map[environmentTextCode]int{}, `{"1":5,"01":8}`, map[environmentTextCode]int{1: 5, 2: 8}},
		{[]environmentTextCode{}, `["010"]`, []environmentTextCode{3}},
	} {
		cfg := NewConfig()
		if err := cfg.Set("rules", test.prototype); err != nil {
			t.Fatal(err)
		}
		if err := cfg.ApplyEnvironment(environmentStub{"RULES": test.raw}); err != nil {
			t.Errorf("合法的 %T 被拒绝: %v", test.prototype, err)
		} else if got := cfg.Get("rules"); !reflect.DeepEqual(got, test.want) {
			t.Errorf("%T 解码值为 %#v，期望 %#v", test.prototype, got, test.want)
		}
	}
}

func TestFileAndEnvironmentKeepLargeJSONNumbers(t *testing.T) {
	const raw = `{"max":1e309,"min":-1e309}`
	dir := t.TempDir()
	file := filepath.Join(dir, "limits.json")
	if err := os.WriteFile(file, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, load := range []func(*Config) error{
		func(cfg *Config) error { return cfg.Load(file, "limits") },
		func(cfg *Config) error { return cfg.LoadAll(dir) },
		func(cfg *Config) error {
			if err := cfg.Set("app.limits", map[string]any{}); err != nil {
				return err
			}
			if err := cfg.ApplyEnvironment(environmentStub{"APP_LIMITS": raw}); err != nil {
				return err
			}
			return cfg.Set("limits", cfg.Get("app.limits"))
		},
	} {
		cfg := NewConfig()
		if err := load(cfg); err != nil {
			t.Errorf("加载合法大数失败: %v", err)
			continue
		}
		encoded, err := json.Marshal(cfg.GetMap("limits"))
		if err != nil || string(encoded) != raw || cfg.Get("limits.min") != json.Number("-1e309") {
			t.Fatalf("大数字面量未保留: %s %v", encoded, err)
		}
		if _, err := cfg.GetIntStrict("limits.max"); err == nil {
			t.Fatal("超出平台整数范围应拒绝转换")
		}
	}
}
