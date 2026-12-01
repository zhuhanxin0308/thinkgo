package openapi_test

import (
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
)

// 同一份文档同时需要原生字长计数与精确数值域观察，两个校验都应使用各自的原始声明。
func TestExactCountAndNumberDomainShareInvoice(t *testing.T) {
	for _, mode := range []string{"宽上限", "宽下限", "实际访问越域费率"} {
		t.Run(mode, func(t *testing.T) {
			r := pricingRegistry(t)
			limit := uint64(math.MaxUint64)
			label := openapi3.NewStringSchema()
			if mode == "宽下限" {
				label.MinLength = limit
			} else {
				label.MaxLength = &limit
			}
			rate := openapi3.NewFloat64Schema()
			rate.DynamicAnchor = "price"
			rate.Extensions = map[string]any{"minimum": unreadableRate}
			invoice := openapi3.NewObjectSchema()
			invoice.Defs = openapi3.Schemas{"Rate": openapi3.NewSchemaRef("", rate)}
			invoice.Properties["label"] = openapi3.NewSchemaRef("", label)
			if mode == "实际访问越域费率" {
				price := openapi3.NewFloat64Schema()
				price.DynamicRef = "#price"
				invoice.Properties["rate"] = openapi3.NewSchemaRef("", price)
			}
			invoice.Default = map[string]any{"label": "订", "id": json.Number("9007199254740993"), "rate": 2}
			addPricingSchema(t, r, "Invoice", invoice)
			wire, err := r.JSON(t.Context())
			original := strconv.FormatUint(limit, 10)
			switch mode {
			case "宽上限":
				if err != nil || !strings.Contains(string(wire), original) || !strings.Contains(string(wire), unreadableRate.String()) {
					t.Fatalf("组合校验使合法订单丢失原声明：%s，%v", wire, err)
				}
			case "宽下限":
				if !errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), "/label") || !strings.Contains(err.Error(), original) {
					t.Fatalf("组合校验丢失真正的说明长度下限：%v", err)
				}
			default:
				if !errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), "精确校验器") {
					t.Fatalf("组合校验漏掉真实引用的费率断言：%v", err)
				}
			}
		})
	}
}
