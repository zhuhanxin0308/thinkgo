package validate

import "testing"

// 语言包、直接文本以及内置消息都只解释原模板，不解释字段别名或参数里的占位符。
func TestViolationRendersOnlyOriginalTemplate(t *testing.T) {
	const display = "Template {:rule} {:param}"
	language := validationTestLanguage(t)
	for _, tc := range []struct {
		name, rule, message, locale, want string
		translate                         bool
	}{
		{"内置必填", "required", "", "", display + " is required", false},
		{"翻译回退", "required", "", "fr-fr", display + "不能为空", true},
		{"翻译键", "required", "custom", "en-us", display + " needed by required", true},
		{"未翻译的直接文本", "required", "field={:field}", "en-us", "field=" + display, true},
		{"规则参数", "eq:{:field}", "{:param} / {:field}", "", "{:field} / " + display, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := NewValidator().SetRules(map[string]string{"label|" + display: tc.rule})
			if tc.translate {
				v.SetLang(language)
			}
			v.SetMessages(map[string]string{"label": tc.message})
			data := map[string]any{"label": ""}
			if tc.rule != "required" {
				data["label"] = "ordinary"
			}
			result, err := v.Validate(data, WithLocale(tc.locale))
			if err != nil || result.Valid() || result.FirstError() != tc.want || result.Violations()[0].Alias != display {
				t.Fatalf("消息或别名发生改变：%v，期望 %q，错误 %v", result.Violations(), tc.want, err)
			}
		})
	}
}
