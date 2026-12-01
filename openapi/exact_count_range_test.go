package openapi

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

// 极大数学整数的计数可按有效数字与指数裁决，不需要构造完整有理数。
// 两个观察词汇同时生效时，计数比较及诊断仍应读取原始声明。
func TestExactCountReadsOriginalAcrossRationalProjection(t *testing.T) {
	const large = json.Number("1e1000001")
	for _, prefix := range []string{"min", "max"} {
		scope := &exactNumberScope{}
		c, err := newExactSchemaCompiler(map[string]any{prefix + "Length": large}, "", false, scope)
		if err != nil {
			t.Fatal(err)
		}
		s := exactBridgeTestSchema(t, c, "")
		err = scope.validate(s, "说明")
		if prefix == "max" && err != nil || prefix == "min" && (err == nil || !strings.Contains(err.Error(), large.String())) {
			t.Errorf("%sLength 误用元 Schema 的结构投影：%v", prefix, err)
		}
	}
}

func TestExactSchemaCountRange(t *testing.T) {
	const wide = "18446744073709551615"
	for _, tc := range []struct {
		name   string
		schema string
		sample string
	}{
		{"Length", `"type":"string"`, `"订"`},
		{"Items", `"type":"array","items":{"type":"string"}`, `["单"]`},
		{"Properties", `"type":"object"`, `{"订单":true}`},
		{"Contains", `"type":"array","contains":{"type":"string"}`, `["订",1]`},
	} {
		for _, limit := range []string{"min", "max"} {
			keyword := limit + tc.name
			t.Run(keyword, func(t *testing.T) {
				source := fmt.Sprintf(`{"properties":{"order":{%s,"%s":%s}}}`, tc.schema, keyword, wide)
				instance := exactBridgeTestValue(t, `{"order":`+tc.sample+`}`)
				for _, legacy := range []bool{false, true} {
					c := exactBridgeTestCompiler(t, source, "", legacy)
					s := exactBridgeTestSchema(t, c, "")
					err := s.Validate(instance)
					if limit == "max" {
						if err != nil {
							t.Errorf("legacy=%v，合法订单被拒绝：%v", legacy, err)
						}
					} else if err == nil || !strings.Contains(err.Error(), "/order") || !strings.Contains(err.Error(), wide) {
						t.Errorf("legacy=%v，错误的下限应在订单位置报告：%v", legacy, err)
					}
				}
			})
		}
	}
}

func TestExactCountNativeWordWidth(t *testing.T) {
	for _, limit := range []uint64{1 << 31, 1 << 32, 1<<32 + 3} {
		// 三个上限在 32 位机器上分别回绕为负数、零和小正数。
		for _, legacy := range []bool{false, true} {
			for _, tc := range []struct {
				keyword  string
				instance string
			}{
				{"Length", `"订单编号"`},
				{"Items", `[1,2,3,4]`},
				{"Properties", `{"A":1,"B":2,"C":3,"D":4}`},
			} {
				for _, prefix := range []string{"max", "min"} {
					source := fmt.Sprintf(`{"%s%s":%d}`, prefix, tc.keyword, limit)
					c := exactBridgeTestCompiler(t, source, "", legacy)
					err := exactBridgeTestSchema(t, c, "").Validate(exactBridgeTestValue(t, tc.instance))
					if (err == nil) != (prefix == "max") {
						t.Errorf("legacy=%v，Schema=%s：%v", legacy, source, err)
					}
				}
			}
		}
	}
}

func TestExactCountRetainsOrdinaryMetaschemaChecks(t *testing.T) {
	c := exactBridgeTestCompiler(t, fmt.Sprintf(`{"maxLength":%d,"title":true}`, uint64(math.MaxUint64)), "", false)
	if _, err := c.Compile(exactOpenAPIDocumentURL); err == nil {
		t.Fatal("超宽长度不应使不合法的文档注解通过元 Schema 检查")
	}
}

func TestExactCountIntegralDecimalRepresentations(t *testing.T) {
	for _, number := range []string{"18446744073709551616", "18446744073709551619.0", "2e20"} {
		// 后端还接受小数点或指数表示的数学整数，溢出可能回绕成零或很小的正数。
		for _, legacy := range []bool{false, true} {
			for _, prefix := range []string{"min", "max"} {
				source := fmt.Sprintf(`{"%sLength":%s}`, prefix, number)
				c := exactBridgeTestCompiler(t, source, "", legacy)
				err := exactBridgeTestSchema(t, c, "").Validate("订单编号")
				if prefix == "max" && err != nil || prefix == "min" && (err == nil || !strings.Contains(err.Error(), number)) {
					t.Errorf("legacy=%v，%s：%v", legacy, source, err)
				}
			}
		}
	}
}

func TestExactCountContainsKeepsDraftAndEvaluation(t *testing.T) {
	const format = "thinkgo-wide-contains-item"
	var calls []string
	openapi3.DefineStringFormatValidator(format, openapi3.NewCallbackValidator(func(value string) error {
		calls = append(calls, value)
		return nil
	}))
	t.Cleanup(func() { delete(openapi3.SchemaStringFormats, format) })
	for _, tc := range []struct {
		name   string
		schema string
		sample string
		valid  bool
		calls  string
	}{
		{"匹配标记用于剩余项", `"contains":{"format":"` + format + `"},"maxContains":18446744073709551615,"unevaluatedItems":false`, `["订","单"]`, true, "订单"},
		{"无匹配仍须拒绝", `"contains":{"type":"string"},"maxContains":18446744073709551615`, `[0]`, false, ""},
		{"下限失败仍逐项执行", `"contains":{"format":"` + format + `"},"minContains":18446744073709551615`, `["订","单"]`, false, "订单"},
		{"旧方言忽略计数", `"$schema":"http://json-schema.org/draft-07/schema#","contains":{"type":"string"},"minContains":18446744073709551615`, `["订"]`, true, ""},
		{"省略匹配规则", `"minContains":18446744073709551615`, `["订"]`, true, ""},
		{"业务常量原值", `"const":{"maxItems":18446744073709551615}`, `{"maxItems":18446744073709551615}`, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls = nil
			c := exactBridgeTestCompiler(t, "{"+tc.schema+"}", "", false)
			err := exactBridgeTestSchema(t, c, "").Validate(exactBridgeTestValue(t, tc.sample))
			if (err == nil) != tc.valid || strings.Join(calls, "") != tc.calls {
				t.Errorf("验证错误=%v，实际格式回调=%v", err, calls)
			}
		})
	}
}

func TestExactCountDynamicScopeSelectsOuterUnsignedLimit(t *testing.T) {
	// 最外层资源只在动态作用域中提供订单规则，从未被普通引用直接命中。
	const source = `{
		"$id":"https://orders.example/root",
		"$defs":{
			"outer":{"$dynamicAnchor":"order","maxLength":18446744073709551615},
			"line":{"$id":"line","$defs":{"inner":{"$dynamicAnchor":"order","type":"boolean"}},"properties":{"id":{"$dynamicRef":"#order"}}}
		},
		"$ref":"line"
	}`
	c := exactBridgeTestCompiler(t, source, "", false)
	if err := exactBridgeTestSchema(t, c, "").Validate(exactBridgeTestValue(t, `{"id":"订"}`)); err != nil {
		t.Fatal(err)
	}
}
