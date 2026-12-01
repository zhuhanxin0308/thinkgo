package openapi_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
)

// 两个值在常规结构中都会下溢，只有前者能交给精确校验器参与比较。
const (
	smallRate      = json.Number("1e-8192")
	unreadableRate = json.Number("1e-1000001")
)

func pricingRegistry(t *testing.T) *openapi.Registry {
	t.Helper()
	r, err := openapi.NewRegistry(openapi3.Info{Title: "计价", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func addPricingSchema(t *testing.T, r *openapi.Registry, name string, schema *openapi3.Schema) {
	t.Helper()
	if err := r.AddSchema(name, openapi3.NewSchemaRef("", schema)); err != nil {
		t.Fatal(err)
	}
}

func TestExactNumberDomainForPublishedAssertions(t *testing.T) {
	for _, keyword := range []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf", "enum", "const"} {
		t.Run(keyword, func(t *testing.T) {
			r := pricingRegistry(t)
			s := openapi3.NewFloat64Schema().WithDefault(json.Number("1"))
			switch keyword {
			case "enum":
				// 枚举内即使还有一个完全匹配的选项，也不能把不可比较的成员换为另一个数。
				s.Enum = []any{json.Number("1"), map[string]any{"cost": []any{unreadableRate}}}
			case "const":
				s.Const = map[string]any{"cost": []any{unreadableRate}}
			default:
				s.Extensions = map[string]any{keyword: unreadableRate}
			}
			addPricingSchema(t, r, "Rate", s)
			_, err := r.JSON(t.Context())
			if !errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), "精确校验器") {
				t.Fatalf("约束 %s 未报告数值范围：%v", keyword, err)
			}
			// 发布失败后仍可注册新的组件。
			addPricingSchema(t, r, "Currency", openapi3.NewStringSchema())
		})
	}
}

func TestExactNumberDomainForDocumentSamples(t *testing.T) {
	for _, site := range []string{"默认值", "Schema示例", "参数示例", "命名媒体示例"} {
		for _, rate := range []json.Number{smallRate, unreadableRate} {
			t.Run(site+"/"+rate.String(), func(t *testing.T) {
				r := pricingRegistry(t)
				// 实例中的 minimum 与 x-price 都是业务数据。其名字不能改变数字的校验方式。
				value := map[string]any{"minimum": []any{map[string]any{"x-price": rate}}}
				schema := openapi3.NewObjectSchema()
				op := openapi3.NewOperation()
				op.OperationID = "price"
				response := openapi3.NewResponse().WithDescription("价格").WithJSONSchema(schema)
				op.AddResponse(http.StatusOK, response)
				switch site {
				case "默认值":
					schema.Default = value
				case "Schema示例":
					schema.Example = value
				case "参数示例":
					param := openapi3.NewQueryParameter("price").WithSchema(schema)
					param.Example = value
					op.AddParameter(param)
				case "命名媒体示例":
					response.Content["application/json"].Examples = openapi3.Examples{"regular": {Value: &openapi3.Example{Value: value}}}
				}
				if err := r.Register(http.MethodGet, "/price", op); err != nil {
					t.Fatal(err)
				}
				wire, err := r.JSON(t.Context())
				if rate == unreadableRate {
					if !errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), "精确校验器") {
						t.Fatalf("%s 未报告数值范围：%v", site, err)
					}
				} else if err != nil || !strings.Contains(string(wire), rate.String()) {
					t.Fatalf("%s 未保留受支持的值：%s，%v", site, wire, err)
				}
			})
		}
	}
}

func TestExactNumberDomainKeepsNonAssertions(t *testing.T) {
	r := pricingRegistry(t)
	s := openapi3.NewObjectSchema()
	s.Default = map[string]any{"minimum": unreadableRate.String(), "id": json.Number("9007199254740993")}
	s.Extensions = map[string]any{"x-billing": map[string]any{"const": unreadableRate}}
	s.Examples = []any{unreadableRate}
	unused := openapi3.NewFloat64Schema()
	unused.Extensions = map[string]any{"multipleOf": unreadableRate}
	s.Defs = openapi3.Schemas{"future": openapi3.NewSchemaRef("", unused)}
	addPricingSchema(t, r, "Invoice", s)
	addPricingSchema(t, r, "FutureRate", unused)
	wire, err := r.JSON(t.Context())
	if err != nil || strings.Count(string(wire), unreadableRate.String()) != 5 {
		t.Fatalf("元数据、未引用的定义和普通文本应保留原文：%s，%v", wire, err)
	}
}

func TestExactNumberDomainRespectsDialectAndRefs(t *testing.T) {
	for _, sample := range []struct {
		dialect string
		keyword string
		invalid bool
	}{
		{"https://json-schema.org/draft/2020-12/schema", "const", true},
		{"http://json-schema.org/draft-04/schema#", "const", false},
		{"urn:thinkgo:private:invoice#", "const", false},
		{"urn:thinkgo:private:invoice#", "minimum", true},
	} {
		t.Run(sample.dialect+"/"+sample.keyword, func(t *testing.T) {
			r := pricingRegistry(t)
			s := openapi3.NewFloat64Schema().WithDefault(json.Number("9007199254740993"))
			s.SchemaDialect = sample.dialect
			s.Extensions = map[string]any{sample.keyword: unreadableRate}
			addPricingSchema(t, r, "Price", s)
			_, err := r.JSON(t.Context())
			if sample.invalid && (!errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), "精确校验器")) || !sample.invalid && err != nil {
				t.Fatalf("方言 %q 在 %s 的数值边界出错：%v", sample.dialect, sample.keyword, err)
			}
		})
	}
	t.Run("经过引用的数值下界", func(t *testing.T) {
		r := pricingRegistry(t)
		rate := openapi3.NewFloat64Schema()
		rate.Extensions = map[string]any{"minimum": unreadableRate}
		addPricingSchema(t, r, "Rate", rate)
		invoice := openapi3.NewObjectSchema()
		invoice.Properties["rate"] = openapi3.NewSchemaRef("#/components/schemas/Rate", nil)
		invoice.Default = map[string]any{"rate": json.Number("2")}
		addPricingSchema(t, r, "Invoice", invoice)
		if _, err := r.JSON(t.Context()); !errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), "精确校验器") {
			t.Fatalf("经过组件引用后未识别范围错误：%v", err)
		}
	})
}

// 不能编译的引用本来就不会进入实例校验，原有定位信息应先于样本的数值范围错误。
func TestExactNumberDomainPreservesUnresolvedReference(t *testing.T) {
	for _, rate := range []json.Number{smallRate, unreadableRate} {
		r := pricingRegistry(t)
		s := openapi3.NewFloat64Schema().WithDefault(rate)
		s.DynamicRef = "#/$defs/MissingPrice"
		addPricingSchema(t, r, "Invoice", s)
		if _, err := r.JSON(t.Context()); !errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), "MissingPrice") {
			t.Errorf("未能定位到缺失的定价定义：%v", err)
		}
	}
}

// 动态锚会被编译器预登记，但只有真正经动态引用访问时，该定义才约束眼前的价格。
func TestExactNumberDomainOnlyChecksReachedDynamicAnchors(t *testing.T) {
	for _, referenced := range []bool{false, true} {
		r := pricingRegistry(t)
		s := openapi3.NewFloat64Schema().WithDefault(json.Number("9007199254740993"))
		rate := openapi3.NewFloat64Schema()
		rate.DynamicAnchor = "future"
		rate.Extensions = map[string]any{"minimum": unreadableRate}
		s.Defs = openapi3.Schemas{"Rate": openapi3.NewSchemaRef("", rate)}
		if referenced {
			s.DynamicRef = "#future"
		}
		addPricingSchema(t, r, "Price", s)
		_, err := r.JSON(t.Context())
		if referenced && (!errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), "精确校验器")) || !referenced && err != nil {
			t.Errorf("引用动态锚=%t，实际发布结果 %v", referenced, err)
		}
	}
}
