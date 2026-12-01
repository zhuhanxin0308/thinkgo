package openapi_test

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
)

// 精确订单编号与单字符说明在同一份默认值中，编号精度不应让说明的合法长度上限变成负数。
func TestReviewRegistryKeepsUnsignedMaximumLength(t *testing.T) {
	for _, id := range []json.Number{"7", "9007199254740993"} {
		t.Run(id.String(), func(t *testing.T) {
			registry, err := openapi.NewRegistry(openapi3.Info{Title: "订单", Version: "1"})
			if err != nil {
				t.Fatal(err)
			}
			limit := uint64(math.MaxUint64)
			label := openapi3.NewStringSchema()
			label.MaxLength = &limit
			order := openapi3.NewObjectSchema()
			order.Properties = openapi3.Schemas{
				"label": openapi3.NewSchemaRef("", label),
				"id":    openapi3.NewSchemaRef("", openapi3.NewIntegerSchema()),
			}
			order.Default = map[string]any{"label": "a", "id": id}
			if err := registry.AddSchema("Order", openapi3.NewSchemaRef("", order)); err != nil {
				t.Fatalf("AddSchema拒绝合法合同：%v", err)
			}
			wire, err := registry.JSON(t.Context())
			if err != nil {
				t.Fatalf("Registry.JSON拒绝单字符的合法默认值：%v", err)
			}
			var document struct {
				Components struct {
					Schemas map[string]struct {
						Default    map[string]json.RawMessage
						Properties map[string]struct{ MaxLength json.RawMessage }
					}
				}
			}
			if err := json.Unmarshal(wire, &document); err != nil {
				t.Fatal(err)
			}
			got := document.Components.Schemas["Order"]
			if string(got.Default["label"]) != `"a"` || string(got.Properties["label"].MaxLength) != "18446744073709551615" {
				t.Fatalf("成功导出的说明或长度上限丢失：%s", wire)
			}
			t.Logf("导出的默认编号=%s，说明=%s，maxLength=%s", got.Default["id"], got.Default["label"], got.Properties["label"].MaxLength)
		})
	}
}

func TestRegistryUnsignedMinimumReportsDeclaredLimit(t *testing.T) {
	registry, err := openapi.NewRegistry(openapi3.Info{Title: "发货", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	details := openapi3.NewObjectSchema()
	details.MinProps = math.MaxUint64
	shipment := openapi3.NewObjectSchema()
	shipment.Properties = openapi3.Schemas{
		"details": openapi3.NewSchemaRef("", details),
		"id":      openapi3.NewSchemaRef("", openapi3.NewIntegerSchema()),
	}
	shipment.Default = map[string]any{"details": map[string]any{"仓库": "杭州"}, "id": json.Number("9007199254740993")}
	if err := registry.AddSchema("Shipment", openapi3.NewSchemaRef("", shipment)); err != nil {
		t.Fatal(err)
	}
	_, err = registry.JSON(t.Context())
	if err == nil {
		t.Fatal("声明需要更多属性的订单不应发布")
	}
	for _, want := range []string{"/components/schemas/Shipment/default", "/details", "minProperties", "18446744073709551615"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("文档错误中缺少 %q：%v", want, err)
		}
	}
}
