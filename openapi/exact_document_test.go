package openapi

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/binding"
	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/route"
)

type exactAmountSource struct {
	Amount int64 `json:"amount" validate:"min:9007199254740993"`
}

func TestValidationLoaderKeepsNativeSamplesAndReferencedCounts(t *testing.T) {
	// 直接 uint64 字段的科学记数法由上游的 YAML 兼容解码读取，普通整数走 JSON。
	for _, ordinary := range []string{"100", "1e2", `"invalid"`} {
		raw := `{"openapi":"3.1.0","info":{"title":"订单","version":"1"},"paths":{},"components":{"schemas":{
			"Ordinary":{"maxLength":` + ordinary + `,"default":7},
			"Order":{"additionalProperties":{"minLength":9007199254740993,"maxLength":18446744073709551615}},
			"Alias":{"$ref":"#/components/schemas/Order/additionalProperties"},
			"Sibling":{"$ref":"#/components/schemas/Order/additionalProperties","description":"订单别名"}}}}`
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.UseNumber()
		var source map[string]any
		if err := decoder.Decode(&source); err != nil {
			t.Fatal(err)
		}
		doc, err := loadValidationDocument(t.Context(), []byte(raw), source, true)
		if ordinary == `"invalid"` {
			// 只留下普通结构错误的对照文档，直接向原加载器取得 JSON 与 YAML 的组合诊断。
			control := strings.NewReplacer("9007199254740993", "1", "18446744073709551615", "1").Replace(raw)
			_, native := openapi3.NewLoader().LoadFromData([]byte(control))
			if err == nil || native == nil || err.Error() != native.Error() {
				t.Errorf("应保留加载器的组合错误：得到 %v，原生 %v", err, native)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		schemas := doc.Components.Schemas
		child := schemas["Order"].Value.AdditionalProperties.Schema.Value
		sibling := schemas["Sibling"].Value
		if child != schemas["Alias"].Value || *child.MaxLength != math.MaxUint64 || sibling.MinLength != 1<<53+1 ||
			sibling.Description != "订单别名" || schemas["Ordinary"].Value.Default != float64(7) || child.Origin != nil {
			t.Errorf("计数、别名或原生样本在 %s 解码后不一致：上限 %d，别名下限 %d，样本 %T",
				ordinary, *child.MaxLength, sibling.MinLength, schemas["Ordinary"].Value.Default)
		}
	}
}

func registryWithExactAmount(t *testing.T) (*Registry, *openapi3.SchemaRef) {
	t.Helper()
	registry, err := NewRegistry(openapi3.Info{Title: "金额", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := RegisterTyped[exactAmountSource, string](registry, http.MethodPost, "/amount", "amount", http.StatusOK); err != nil {
		t.Fatal(err)
	}
	for name, ref := range registry.document.Components.Schemas {
		if ref.Value.Properties["amount"] != nil {
			return registry, openapi3.NewSchemaRef("#/components/schemas/"+name+"/properties/amount", nil)
		}
	}
	t.Fatal("未找到金额组件")
	return nil, nil
}

// 自定义参数、命名响应和嵌套的附加属性都可引用绑定器定义的同一个精确金额。
func TestExactDocumentChecksEveryAmountExampleAtItsSource(t *testing.T) {
	for _, source := range []string{"parameter", "response", "additionalProperties", "encodingHeader"} {
		for _, n := range []json.Number{"9007199254740992", "9007199254740993"} {
			t.Run(source+"/"+n.String(), func(t *testing.T) {
				registry, ref := registryWithExactAmount(t)
				operation := validOperation("example")
				media := &openapi3.MediaType{Schema: ref}
				response := operation.Responses.Value("200").Value
				response.Content = openapi3.Content{"application/json": media}
				switch source {
				case "parameter":
					p := openapi3.NewQueryParameter("amount")
					p.Schema, p.Example = ref, n
					operation.Parameters = openapi3.Parameters{&openapi3.ParameterRef{Value: p}}
				case "response":
					media.Examples = openapi3.Examples{"样本/~": {Value: openapi3.NewExample(n)}}
				case "additionalProperties", "encodingHeader":
					amount := &openapi3.Schema{AllOf: openapi3.SchemaRefs{ref}, Default: n}
					if source == "encodingHeader" {
						// 编码头用内联约束验证自己的默认值，内部组件引用由其他路径覆盖。
						bound := float64(9007199254740992)
						amount = openapi3.NewIntegerSchema()
						amount.ExclusiveMin.Value, amount.Default = &bound, n
					}
					object := openapi3.NewObjectSchema()
					object.AdditionalProperties.Schema = openapi3.NewSchemaRef("", amount)
					objectRef := openapi3.NewSchemaRef("", object)
					if source == "additionalProperties" {
						media.Schema = objectRef
					} else {
						media.Encoding = map[string]*openapi3.Encoding{"payload": {Headers: openapi3.Headers{
							"X-Amount": {Value: &openapi3.Header{Parameter: openapi3.Parameter{Schema: objectRef}}},
						}}}
					}
				}
				if err := registry.Register(http.MethodGet, "/samples", operation); err != nil {
					t.Fatal(err)
				}
				wire, err := registry.JSON(t.Context())
				if n == "9007199254740992" {
					if !errors.Is(err, ErrInvalidDocument) || registry.frozen {
						t.Fatalf("低于金额下界的示例被接纳：文档 %d 字节，错误 %v", len(wire), err)
					}
				} else if err != nil || !strings.Contains(string(wire), n.String()) {
					t.Fatalf("精确边界被拒绝或丢失：%s %v", wire, err)
				}
			})
		}
	}
}

// 一个组合只由一次精确判断选择分支，不能先以舍入后的条件裁定分支、再检查数值。
func TestExactDocumentChoosesBranchesWithTheOriginalAmount(t *testing.T) {
	const sample json.Number = "9007199254740992"
	for _, kind := range []string{"allOf", "anyOf", "oneOf", "if"} {
		t.Run(kind, func(t *testing.T) {
			registry, amount := registryWithExactAmount(t)
			s := openapi3.NewSchema()
			s.Example = sample
			stringRef := openapi3.NewSchemaRef("", openapi3.NewStringSchema())
			matching := openapi3.NewSchemaRef("", openapi3.NewIntegerSchema())
			shouldPass := false
			switch kind {
			case "allOf":
				s.AllOf = openapi3.SchemaRefs{amount, matching}
			case "anyOf":
				s.AnyOf = openapi3.SchemaRefs{amount, stringRef}
			case "oneOf":
				s.OneOf = openapi3.SchemaRefs{amount, matching}
				shouldPass = true
			case "if":
				s.If, s.Then, s.Else = amount, stringRef, matching
				shouldPass = true
			}
			if err := registry.AddSchema("Rule", openapi3.NewSchemaRef("", s)); err != nil {
				t.Fatal(err)
			}
			_, err := registry.JSON(t.Context())
			if (err == nil) != shouldPass {
				t.Fatalf("组合规则 %s 对金额 %s 的判断错误：%v", kind, sample, err)
			}
		})
	}
}

// Handle 与 RegisterTyped 共用精确投影，处理器的成功状态、字符串媒体类型和路由同步提交。
func TestHandlePreservesExactQueryDefaults(t *testing.T) {
	type input struct {
		binding.Input
		Amount int64 `query:"amount" validate:"gt:9007199254740992" default:"9007199254740993"`
	}
	registry, err := NewRegistry(openapi3.Info{Title: "金额", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	router := route.NewRouter()
	if err := Handle(router, registry, Operation{Method: http.MethodGet, Path: "/rates", OperationID: "rates", SuccessStatus: http.StatusAccepted}, func(input) string { return "ok" }); err != nil {
		t.Fatal(err)
	}
	if err := registry.ValidateRouter(router, "/rates"); err != nil {
		t.Fatal(err)
	}
	wire, err := registry.JSON(t.Context())
	if err != nil || !strings.Contains(string(wire), `"default":9007199254740993`) || !strings.Contains(string(wire), `"202":{"content":{"application/json"`) {
		t.Fatalf("处理器的精确参数、响应体或状态丢失：%s %v", wire, err)
	}
}

// 第三方以公共 AddSchema 预先登记的组件若只差一个超浮点精度的金额，不能被类型注册覆盖。
func TestExactComponentConflictLeavesRouteAndPriorSchemaIntact(t *testing.T) {
	built, _ := registryWithExactAmount(t)
	registry, err := NewRegistry(openapi3.Info{Title: "金额", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	for name, component := range built.document.Components.Schemas {
		p := component.Value.Properties["amount"]
		if p == nil {
			continue
		}
		constraint := p.Value.AllOf[0].Value
		previous := float64(9007199254740992)
		constraint.Min = &previous
		delete(constraint.Extensions, "minimum")
		if err := registry.AddSchema(name, component); err != nil {
			t.Fatal(err)
		}
	}
	err = RegisterTyped[exactAmountSource, string](registry, http.MethodPost, "/amount", "amount", http.StatusOK)
	if !errors.Is(err, ErrDuplicateOperation) {
		t.Fatalf("不同精确边界的组件未报告冲突：%v", err)
	}
	if err := registry.Register(http.MethodPost, "/amount", validOperation("amount")); err != nil {
		t.Fatalf("失败注册残留操作或路由：%v", err)
	}
	wire, err := registry.JSON(t.Context())
	if err != nil || !strings.Contains(string(wire), `"allOf":[{"minimum":9007199254740992}]`) {
		t.Fatalf("旧组件已被替换或遗漏：%s %v", wire, err)
	}
}

// 金额要求精确比较时，同一实例中另一字段的 null 仍由原先普通内部引用的语义判定。
func TestExactDocumentKeepsLegacyNullRulesInsideNumericSample(t *testing.T) {
	for _, allow := range []bool{false, true} {
		registry, amount := registryWithExactAmount(t)
		note := openapi3.NewSchema()
		if allow {
			// 该路径原本在检查 not 前接受显式允许的 null。
			note.Type = &openapi3.Types{"null", "string"}
			note.Not = openapi3.NewSchemaRef("", &openapi3.Schema{Type: &openapi3.Types{"null"}})
		}
		record := openapi3.NewObjectSchema()
		record.Properties = openapi3.Schemas{"amount": amount, "note": openapi3.NewSchemaRef("", note)}
		record.Default = map[string]any{"amount": json.Number("9007199254740993"), "note": nil}
		if err := registry.AddSchema("Record", openapi3.NewSchemaRef("", record)); err != nil {
			t.Fatal(err)
		}
		if _, err := registry.JSON(t.Context()); (err == nil) != allow {
			t.Errorf("显式允许 null=%v，旧引用分支失配：%v", allow, err)
		}
	}
}

// 现有手写引用公开保留 x- 扩展；注册时未进入快照的标准兄弟字段不能在校验时再次出现。
func TestExactDocumentUsesThePublishedSchemaReference(t *testing.T) {
	registry, ref := registryWithExactAmount(t)
	ref.Extensions = map[string]any{"type": "string", "x-source": "ledger"}
	if err := registry.AddSchema("Alias", ref); err != nil {
		t.Fatal(err)
	}
	operation := validOperation("read")
	media := &openapi3.MediaType{
		Schema:  openapi3.NewSchemaRef("#/components/schemas/Alias", nil),
		Example: json.Number("9007199254740993"),
	}
	operation.Responses.Value("200").Value.Content = openapi3.Content{"application/json": media}
	if err := registry.Register(http.MethodGet, "/read", operation); err != nil {
		t.Fatal(err)
	}
	wire, err := registry.JSON(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err := json.Unmarshal(wire, &result); err != nil {
		t.Fatal(err)
	}
	alias := schemaObject(schemaObject(schemaObject(result["components"])["schemas"])["Alias"])
	if alias["$ref"] != ref.Ref || alias["x-source"] != "ledger" || alias["type"] != nil {
		t.Fatalf("手写引用的已发布内容变更：%v", alias)
	}
}

// 浮点最短 JSON 文本可能与输入一字不差，但浮点数本身代表另一个整数；格式回调仍应收到精确 int64。
func TestExactDocumentFormatInputsBeyondBinaryIntegerPrecision(t *testing.T) {
	const format = "thinkgo-exact-bound-integer"
	var calls []int64
	openapi3.DefineIntegerFormatValidator(format, openapi3.NewCallbackValidator(func(v int64) error {
		calls = append(calls, v)
		return nil
	}))
	t.Cleanup(func() { delete(openapi3.SchemaIntegerFormats, format) })
	for _, sample := range []json.Number{"1000000000000000100", "9223372036854776000"} {
		calls = nil
		r, err := NewRegistry(openapi3.Info{Title: "整数格式", Version: "1"})
		if err != nil {
			t.Fatal(err)
		}
		number := openapi3.NewIntegerSchema()
		number.Format, number.Default = format, sample
		if err := r.AddSchema("Amount", openapi3.NewSchemaRef("", number)); err != nil {
			t.Fatal(err)
		}
		_, err = r.JSON(t.Context())
		if value, parseErr := sample.Int64(); parseErr == nil {
			if err != nil || len(calls) != 1 || calls[0] != value {
				t.Fatalf("整数 %s 的格式回调收到 %v：%v", sample, calls, err)
			}
		} else if !errors.Is(err, ErrInvalidDocument) || len(calls) != 0 {
			t.Fatalf("超出回调域的整数 %s 被作为 %v 交付：%v", sample, calls, err)
		}
	}
}

// 即使整份文档含超浮点精度的 Schema，参数扩展、命名示例结构、媒体互斥与引用仍逐项验证。
func TestExactDocumentPreservesStructuralValidation(t *testing.T) {
	for _, kind := range []string{"parameter-extension", "named-example", "exclusive-examples", "missing-ref"} {
		t.Run(kind, func(t *testing.T) {
			registry, ref := registryWithExactAmount(t)
			operation := validOperation("invalid")
			p := openapi3.NewQueryParameter("amount")
			p.Schema, p.Example = ref, json.Number("9007199254740993")
			operation.Parameters = openapi3.Parameters{&openapi3.ParameterRef{Value: p}}
			media := &openapi3.MediaType{Schema: ref}
			operation.Responses.Value("200").Value.Content = openapi3.Content{"application/json": media}
			switch kind {
			case "parameter-extension":
				p.Extensions = map[string]any{"invalid-extension": true}
			case "named-example":
				media.Examples = openapi3.Examples{"bad": {Value: &openapi3.Example{Value: 3, ExternalValue: "other.json"}}}
			case "exclusive-examples":
				media.Example = json.Number("9007199254740993")
				media.Examples = openapi3.Examples{"other": {Value: openapi3.NewExample(media.Example)}}
			case "missing-ref":
				media.Examples = openapi3.Examples{"bad": {Ref: "#/components/examples/absent"}}
			}
			if err := registry.Register(http.MethodGet, "/invalid", operation); err != nil {
				t.Fatal(err)
			}
			if _, err := registry.JSON(t.Context()); !errors.Is(err, ErrInvalidDocument) || registry.frozen {
				t.Fatalf("不完整的契约通过了发布：%v", err)
			}
		})
	}
}

// json.Number 绑定支持的科学计数法既可作为边界，也可直接作为合法的缺省业务值。
func TestExactDocumentMatchesBindingForScientificDefault(t *testing.T) {
	type input struct {
		Amount json.Number `json:"amount" default:"1e400" validate:"between:+1e399,1e8192"`
	}
	raw := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}"))
	raw.Header.Set("Content-Type", "application/json")
	var got input
	if err := binding.Bind(fwcontext.MustNewRequest(raw), &got); err != nil || got.Amount != "1e400" {
		t.Fatalf("精确缺省金额绑定失败：%v，%v", got, err)
	}
	registry, err := NewRegistry(openapi3.Info{Title: "数量级", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := RegisterTyped[input, string](registry, http.MethodPost, "/large", "large", http.StatusOK); err != nil {
		t.Fatal(err)
	}
	wire, err := registry.JSON(t.Context())
	if err != nil || !strings.Contains(string(wire), `"default":1e400`) || !strings.Contains(string(wire), `"maximum":1e8192`) {
		t.Fatalf("文档未正确保留实际绑定金额：%s %v", wire, err)
	}
}
