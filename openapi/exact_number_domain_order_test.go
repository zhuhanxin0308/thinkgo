package openapi_test

import (
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
)

// 条件不可读取时，组合不能把它当成不匹配再调用备用分支的业务格式。
func TestExactNumberDomainCannotBeNegatedOrSelectAnotherBranch(t *testing.T) {
	const format = "spare-price-format"
	var calls int
	openapi3.DefineNumberFormatValidator(format, openapi3.NewCallbackValidator(func(float64) error {
		calls++
		return nil
	}))
	t.Cleanup(func() { delete(openapi3.SchemaNumberFormats, format) })
	for _, keyword := range []string{"not", "anyOf", "if"} {
		t.Run(keyword, func(t *testing.T) {
			r := pricingRegistry(t)
			s := openapi3.NewFloat64Schema().WithDefault(json.Number("9007199254740993"))
			rule := openapi3.NewFloat64Schema()
			rule.Extensions = map[string]any{"minimum": unreadableRate}
			first := openapi3.NewSchemaRef("", rule)
			spare := openapi3.NewSchemaRef("", openapi3.NewFloat64Schema().WithFormat(format))
			switch keyword {
			case "not":
				s.Not = first
			case "anyOf":
				s.AnyOf = openapi3.SchemaRefs{first, spare}
			case "if":
				s.If, s.Then, s.Else = first, spare, spare
			}
			addPricingSchema(t, r, "Invoice", s)
			if _, err := r.JSON(t.Context()); !errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), "精确校验器") || calls != 0 {
				t.Fatalf("%s 改变不可判定条件的结果：%v，备用格式调用 %d 次", keyword, err, calls)
			}
		})
	}
}

func TestExactNumberDomainPreservesEarlierRulesAndBusinessExit(t *testing.T) {
	const format = "domain-review-format"
	failure := errors.New("定价格式不允许")
	for _, mode := range []string{"const", "enum", "format", "panic", "panic(nil)", "Goexit"} {
		t.Run(mode, func(t *testing.T) {
			var calls int
			openapi3.DefineNumberFormatValidator(format, openapi3.NewCallbackValidator(func(float64) error {
				calls++
				switch mode {
				case "panic":
					panic(failure)
				case "panic(nil)":
					panic(nil)
				case "Goexit":
					runtime.Goexit()
				}
				return failure
			}))
			t.Cleanup(func() { delete(openapi3.SchemaNumberFormats, format) })
			r := pricingRegistry(t)
			s := openapi3.NewFloat64Schema().WithFormat(format).WithDefault(json.Number("9007199254740993"))
			s.Extensions = map[string]any{"minimum": unreadableRate}
			switch mode {
			case "const":
				s.Const = json.Number("7")
			case "enum":
				s.Enum = []any{json.Number("7")}
			}
			addPricingSchema(t, r, "Invoice", s)
			var returned, resumed bool
			var cause any
			var err error
			done := make(chan struct{})
			go func() {
				defer close(done)
				func() {
					defer func() { cause = recover() }()
					_, err = r.JSON(t.Context())
					returned = true
				}()
				// 在兼容 panicnil=1 时也能区分 recover 后继续和 Goexit 直接退出。
				resumed = true
			}()
			<-done
			switch mode {
			case "const", "enum":
				if !returned || !errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), "value must be 7") || calls != 0 {
					t.Fatalf("%s 的较早错误丢失：%v，格式调用 %d 次", mode, err, calls)
				}
			case "format":
				if !returned || !errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), failure.Error()) || calls != 1 {
					t.Fatalf("业务错误未保留：%v，调用 %d 次", err, calls)
				}
			case "panic", "panic(nil)":
				if returned || !resumed || calls != 1 || mode == "panic" && cause != failure {
					t.Fatalf("业务 panic 被改变：%v，返回 %t，恢复 %t，调用 %d 次", cause, returned, resumed, calls)
				}
			case "Goexit":
				if returned || resumed || calls != 1 {
					t.Fatalf("业务退出被改变：返回 %t，恢复 %t，调用 %d 次", returned, resumed, calls)
				}
			}
		})
	}
}

// 扩展中的 Schema 只有被动态指针实际选择后才参与编译。该节点的普通引用先于数值比较。
func TestExactNumberDomainRunsOrdinaryRefBeforeNumericAssertion(t *testing.T) {
	const format = "referenced-price-format"
	var calls int
	var earlier error
	openapi3.DefineNumberFormatValidator(format, openapi3.NewCallbackValidator(func(float64) error {
		calls++
		return earlier
	}))
	t.Cleanup(func() { delete(openapi3.SchemaNumberFormats, format) })
	for _, rate := range []json.Number{smallRate, unreadableRate} {
		calls = 0
		r := pricingRegistry(t)
		s := openapi3.NewFloat64Schema().WithDefault(json.Number("9007199254740993"))
		s.DynamicRef = "#/x-rule"
		s.Defs = openapi3.Schemas{"Price": openapi3.NewSchemaRef("", openapi3.NewFloat64Schema().WithFormat(format))}
		s.Extensions = map[string]any{"x-rule": map[string]any{"$ref": "#/$defs/Price", "minimum": rate}}
		addPricingSchema(t, r, "Invoice", s)
		_, err := r.JSON(t.Context())
		if calls != 1 || rate == smallRate && err != nil || rate == unreadableRate && (!errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), "精确校验器")) {
			t.Errorf("下界 %s 的引用调用 %d 次，文档错误 %v", rate, calls, err)
		}
		if rate == unreadableRate {
			// 发布失败的登记表可再次验证，较早引用的错误应与无法读取的断言一同报告。
			earlier = errors.New("引用的价格格式禁止发布")
			_, err = r.JSON(t.Context())
			if calls != 2 || !errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), earlier.Error()) || !strings.Contains(err.Error(), "精确校验器") {
				t.Errorf("较早的引用错误没有归还：调用 %d 次，错误 %v", calls, err)
			}
		}
	}
}

// 值为对象时数值边界不参与判断，普通引用必须原样传回动态选中的约束与已经校验的属性。
func TestExactNumberDomainKeepsReferenceScopeAndEvaluatedProperties(t *testing.T) {
	for _, currency := range []string{"USD", "EUR"} {
		r := pricingRegistry(t)
		outer := openapi3.NewStringSchema()
		outer.DynamicAnchor, outer.Const = "currency", "USD"
		inner := openapi3.NewStringSchema()
		inner.DynamicAnchor, inner.Const = "currency", "EUR"
		catalog := openapi3.NewObjectSchema()
		catalog.SchemaID = "catalog"
		catalog.Defs = openapi3.Schemas{"Currency": openapi3.NewSchemaRef("", inner)}
		code := openapi3.NewStringSchema()
		code.DynamicRef = "#currency"
		catalog.Properties["currency"] = openapi3.NewSchemaRef("", code)
		invoice := openapi3.NewObjectSchema()
		invoice.Defs = openapi3.Schemas{"Currency": openapi3.NewSchemaRef("", outer), "Catalog": openapi3.NewSchemaRef("", catalog)}
		line := openapi3.NewObjectSchema()
		line.DynamicRef = "#/x-rule"
		invoice.Properties["line"] = openapi3.NewSchemaRef("", line)
		invoice.Extensions = map[string]any{"x-rule": map[string]any{"$ref": "catalog", "minimum": unreadableRate, "unevaluatedProperties": false}}
		invoice.Default = map[string]any{"id": json.Number("9007199254740993"), "line": map[string]any{"currency": currency}}
		addPricingSchema(t, r, "Invoice", invoice)
		_, err := r.JSON(t.Context())
		if currency == "USD" && err != nil || currency == "EUR" && (!errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), "/line/currency")) {
			t.Errorf("未保留货币的外层作用域或已验证属性：%q，%v", currency, err)
		}
	}
}
