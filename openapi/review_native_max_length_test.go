package openapi_test

import (
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
)

// 普通与精确订单编号都可与长说明共存，计数上限应保持原声明。
func TestReviewRegistryKeepsUnsignedMaximumLength(t *testing.T) {
	description := strings.Repeat("a", 512)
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
			order.Default = map[string]any{"label": description, "id": id}
			if err := registry.AddSchema("Order", openapi3.NewSchemaRef("", order)); err != nil {
				t.Fatalf("AddSchema拒绝合法合同：%v", err)
			}
			wire, err := registry.JSON(t.Context())
			if err != nil {
				t.Fatalf("Registry.JSON 拒绝合法说明：%v", err)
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
			if string(got.Default["label"]) != strconv.Quote(description) || string(got.Properties["label"].MaxLength) != "18446744073709551615" {
				t.Fatalf("成功导出的说明或长度上限丢失：%s", wire)
			}
			t.Logf("导出的默认编号=%s，说明=%s，maxLength=%s", got.Default["id"], got.Default["label"], got.Properties["label"].MaxLength)
		})
	}
}

func TestRegistryCountDispatch(t *testing.T) {
	const wide = uint64(1 << 63)
	for _, tc := range []struct {
		name    string
		keyword string
		limit   uint64
		sample  any
		valid   bool
	}{
		{"说明", "maxLength", wide, "a", true},
		{"普通长说明", "maxLength", math.MaxUint64, strings.Repeat("a", 512), true},
		{"本机符号位", "maxLength", 1 << 31, "字", true},
		{"本机字长", "maxLength", 1<<32 + 3, "abcd", true},
		{"超出本机下限", "minLength", wide, "a", false},
		{"浮点舍入下限", "minLength", 1<<53 + 1, "字", false},
		{"字符串数组", "maxItems", wide, []string{"收货", "发货"}, true},
		{"匹配字符串", "maxContains", wide, []string{"收货", "发货"}, true},
		{"字符串对象", "maxProperties", wide, map[string]string{"订单": "发货"}, true},
		{"相邻普通上限", "maxLength", 1, "汉字", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := pricingRegistry(t)
			var schema *openapi3.Schema
			switch tc.keyword {
			case "maxItems", "maxContains":
				schema = openapi3.NewArraySchema().WithItems(openapi3.NewStringSchema())
				if tc.keyword == "maxContains" {
					schema.Contains = openapi3.NewSchemaRef("", openapi3.NewStringSchema())
					schema.MaxContains = &tc.limit
				} else {
					schema.MaxItems = &tc.limit
				}
			case "maxProperties":
				schema = openapi3.NewObjectSchema()
				schema.MaxProps = &tc.limit
			case "minLength":
				schema = openapi3.NewStringSchema()
				schema.MinLength = tc.limit
			default:
				schema = openapi3.NewStringSchema()
				schema.MaxLength = &tc.limit
			}
			addPricingSchema(t, r, "Parcel", schema.WithDefault(tc.sample))
			wire, err := r.JSON(t.Context())
			limit := strconv.FormatUint(tc.limit, 10)
			if !tc.valid {
				if !errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), limit) {
					t.Fatalf("实际错误缺少原始计数 %s：%v", limit, err)
				}
				if tc.keyword == "minLength" && !strings.Contains(err.Error(), "/components/schemas/Parcel/default") {
					t.Fatalf("下限错误缺少实际默认值位置：%v", err)
				}
				return
			}
			if err != nil || !strings.Contains(string(wire), strconv.Quote(tc.keyword)+":"+limit) {
				t.Fatalf("导出未保留 %s=%s：%s，%v", tc.keyword, limit, wire, err)
			}
		})
	}
}

func TestRegistryCountWithIndependentExactSample(t *testing.T) {
	r := pricingRegistry(t)
	label := openapi3.NewStringSchema()
	label.Example = "发货"
	limit := uint64(1 << 63)
	label.MaxLength = &limit
	addPricingSchema(t, r, "Label", label)
	addPricingSchema(t, r, "InvoiceID", openapi3.NewIntegerSchema().WithDefault(json.Number("9007199254740993")))
	if _, err := r.Handler(t.Context()); err != nil {
		t.Fatalf("独立的精确编号影响说明的合法计数：%v", err)
	}
}

func TestRegistryCountKeepsFormatCallbackOrder(t *testing.T) {
	const format = "thinkgo-count-shipping-action"
	var calls []string
	openapi3.DefineStringFormatValidator(format, openapi3.NewCallbackValidator(func(action string) error {
		calls = append(calls, action)
		if action == "退回" {
			return errors.New("该订单不可退回")
		}
		return nil
	}))
	t.Cleanup(func() { delete(openapi3.SchemaStringFormats, format) })
	r := pricingRegistry(t)
	actions := openapi3.NewArraySchema().WithItems(openapi3.NewStringSchema().WithFormat(format))
	limit := uint64(1 << 63)
	actions.MaxItems = &limit
	want := []string{"打包", "出库", "退回"}
	addPricingSchema(t, r, "Actions", actions.WithDefault(want))
	_, err := r.JSON(t.Context())
	if !errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), "/components/schemas/Actions/default") ||
		!strings.Contains(err.Error(), "/2") || !slices.Equal(calls, want) {
		t.Fatalf("格式错误位置或回调顺序发生变化：%v，回调 %v", err, calls)
	}
}

func TestRegistryCountRespectsPatternAndAdditionalPropertiesDialect(t *testing.T) {
	// 此宽整数在附加属性的原生快照往返中保持原值，可以直接观察公开的实例校验。
	const limit = uint64(18_000_000_000_000_000_000)
	const draft4 = "http://json-schema.org/draft-04/schema#"
	const unavailable = "urn:thinkgo:fixture:dialect"
	const patternFormat = "thinkgo-shipment-note"
	for _, dialect := range []string{"https://json-schema.org/draft/2020-12/schema", draft4, unavailable} {
		for _, keyword := range []string{"minLength", "maxLength"} {
			t.Run(dialect+"/"+keyword, func(t *testing.T) {
				r := pricingRegistry(t)
				extra := openapi3.NewStringSchema()
				if keyword == "minLength" {
					extra.MinLength = limit
				} else {
					maximum := limit
					extra.MaxLength = &maximum
				}
				object := openapi3.NewObjectSchema()
				object.SchemaDialect = dialect
				if dialect == draft4 {
					// 两个不同的枚举值投影到同一个浮点数时，原生编译会误判 Draft 4 的唯一性要求。
					codes := openapi3.NewIntegerSchema()
					codes.Enum = []any{json.Number("9007199254740992"), json.Number("9007199254740993")}
					object.Properties["codes"] = openapi3.NewSchemaRef("", codes)
				}
				var matched []string
				openapi3.DefineStringFormatValidator(patternFormat, openapi3.NewCallbackValidator(func(note string) error {
					matched = append(matched, note)
					return nil
				}))
				t.Cleanup(func() { delete(openapi3.SchemaStringFormats, patternFormat) })
				note := openapi3.NewStringSchema().WithFormat(patternFormat)
				object.PatternProperties = openapi3.Schemas{"^note$": openapi3.NewSchemaRef("", note)}
				object.AdditionalProperties.Schema = openapi3.NewSchemaRef("", extra)
				addPricingSchema(t, r, "Shipment", object.WithDefault(map[string]string{"note": "a"}))
				wire, err := r.JSON(t.Context())
				original := strconv.FormatUint(limit, 10)
				if dialect != unavailable && !slices.Equal(matched, []string{"a"}) || dialect == unavailable && len(matched) != 0 {
					t.Errorf("实际模式属性的格式回调与方言不符：%v", matched)
				}
				if dialect == unavailable && keyword == "minLength" {
					if !errors.Is(err, openapi.ErrInvalidDocument) || !strings.Contains(err.Error(), original) ||
						!strings.Contains(err.Error(), "/components/schemas/Shipment/default") || !strings.Contains(err.Error(), "/note") {
						t.Fatalf("回退后应在实际属性报告原始下限 %s：%v", original, err)
					}
					return
				}
				if err != nil || !strings.Contains(string(wire), strconv.Quote(keyword)+":"+original) {
					t.Fatalf("当前方言应接受该属性并保留 %s=%s：%v", keyword, original, err)
				}
				if dialect == draft4 && !strings.Contains(string(wire), `"enum":[9007199254740992,9007199254740993]`) {
					t.Fatal("原始 Draft 4 枚举在发布时丢失精度")
				}
			})
		}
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
