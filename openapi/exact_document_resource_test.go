package openapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

// 核实原有方言回退与嵌套资源的文档内引用如何影响实际可发布的注册表。
func TestExactDocumentPreservesOpenAPIResourceReferences(t *testing.T) {
	for _, mode := range []string{"ordinary", "unknown-dialect", "resource-id", "both"} {
		t.Run(mode, func(t *testing.T) {
			r, amount := registryWithExactAmount(t)
			s := openapi3.NewIntegerSchema()
			if mode == "unknown-dialect" || mode == "both" {
				s.SchemaDialect = "urn:thinkgo:fixture:dialect"
			}
			if mode == "resource-id" || mode == "both" {
				s.SchemaID = "urn:thinkgo:fixture:amount"
			}
			s.AllOf = openapi3.SchemaRefs{amount}
			s.Example = json.Number("9007199254740993")
			if err := r.AddSchema("BusinessAmount", openapi3.NewSchemaRef("", s)); err != nil {
				t.Fatal(err)
			}
			if err := r.Register(http.MethodGet, "/meta", validOperation("meta")); err != nil {
				t.Fatal(err)
			}
			_, err := r.JSON(t.Context())
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

// 注册表原先对未实现的私有方言采用既有 OpenAPI 访值器，校验时不能读取该 URI。
func TestExactDocumentPreservesOfflineDialectFallback(t *testing.T) {
	for _, modern := range []bool{false, true} {
		r, _ := registryWithExactAmount(t)
		s := openapi3.NewIntegerSchema()
		s.SchemaDialect = "urn:thinkgo:fixture:dialect"
		s.Example = json.Number("9007199254740993")
		if modern {
			s.If = openapi3.NewSchemaRef("", openapi3.NewIntegerSchema())
			s.Then = openapi3.NewSchemaRef("", openapi3.NewStringSchema())
		}
		if err := r.AddSchema("CustomDialect", openapi3.NewSchemaRef("", s)); err != nil {
			t.Fatal(err)
		}
		_, err := r.JSON(t.Context())
		if err != nil {
			t.Fatalf("私有方言的既有回退未保留，含现代断言 %v：%v", modern, err)
		}
	}
}

// 私有方言可沿用已有的访值器。另一个 Schema 缺少外部验证资源时，不能借用这份方言声明。
func TestExactDocumentKeepsDialectFallbackLocalToInstance(t *testing.T) {
	const unavailable = "urn:thinkgo:fixture:unpublished"
	for _, declareElsewhere := range []bool{false, true} {
		r, _ := registryWithExactAmount(t)
		if declareElsewhere {
			private := openapi3.NewIntegerSchema()
			private.SchemaDialect = unavailable
			private.Example = json.Number("9007199254740993")
			if err := r.AddSchema("Independent", openapi3.NewSchemaRef("", private)); err != nil {
				t.Fatal(err)
			}
		}
		payment := openapi3.NewObjectSchema()
		payment.Properties = openapi3.Schemas{
			"id":       openapi3.NewSchemaRef("", openapi3.NewIntegerSchema()),
			"currency": openapi3.NewSchemaRef("", &openapi3.Schema{DynamicRef: unavailable + "#currency"}),
		}
		payment.Defs = openapi3.Schemas{"Local": openapi3.NewSchemaRef("", openapi3.NewStringSchema())}
		payment.Example = map[string]any{"id": json.Number("9007199254740993"), "currency": "USD"}
		if err := r.AddSchema("Payment", openapi3.NewSchemaRef("", payment)); err != nil {
			t.Fatal(err)
		}
		if _, err := r.JSON(t.Context()); !errors.Is(err, ErrInvalidDocument) {
			t.Fatalf("无关方言声明 %v，缺失的外部货币约束不应被忽略：%v", declareElsewhere, err)
		}
	}
}

// 旧方言回退跳过数组前缀，却必须精确检查其后的 items；独立子 Schema 的默认值仍单独验证。
func TestExactDocumentKeepsLegacyPrefixAndIndependentDefaults(t *testing.T) {
	for _, source := range []string{"items", "nested-default"} {
		for _, value := range []json.Number{"9007199254740992", "9007199254740993"} {
			t.Run(source+"/"+value.String(), func(t *testing.T) {
				r, amount := registryWithExactAmount(t)
				s := openapi3.NewArraySchema()
				s.SchemaDialect = "urn:thinkgo:fixture:dialect"
				s.Items = amount
				first := openapi3.NewStringSchema()
				s.PrefixItems = openapi3.SchemaRefs{openapi3.NewSchemaRef("", first)}
				s.Example = []any{false, value}
				if source == "nested-default" {
					s.Example = []any{false, json.Number("9007199254740993")}
					s.If = openapi3.NewSchemaRef("", &openapi3.Schema{AllOf: openapi3.SchemaRefs{amount}, Default: value})
				}
				if err := r.AddSchema("Amounts", openapi3.NewSchemaRef("", s)); err != nil {
					t.Fatal(err)
				}
				wire, err := r.JSON(t.Context())
				if value == "9007199254740992" {
					if !errors.Is(err, ErrInvalidDocument) {
						t.Fatalf("失效金额未拒绝：%v", err)
					}
				} else if err != nil || !bytes.Contains(wire, []byte(`"prefixItems":[{"type":"string"}]`)) || !bytes.Contains(wire, []byte(`"$schema":"urn:thinkgo:fixture:dialect"`)) {
					t.Fatalf("有效金额未通过或发布的原方言、前缀已变更：%v", err)
				}
			})
		}
	}
}

// 已知的现代方言继续执行 if/then，并从嵌套资源访问文档级组件，不丢弃其资源标识。
func TestExactDocumentKeepsStandardDialectAtNestedResource(t *testing.T) {
	for _, accept := range []bool{false, true} {
		r, ref := registryWithExactAmount(t)
		s := openapi3.NewIntegerSchema()
		s.SchemaDialect = "https://json-schema.org/draft/2020-12/schema"
		s.SchemaID = "urn:thinkgo:fixture:amount"
		s.If = ref
		s.Then = openapi3.NewSchemaRef("", openapi3.NewStringSchema())
		s.Example = json.Number("9007199254740993")
		if accept {
			s.Example = json.Number("9007199254740992")
		}
		if err := r.AddSchema("Qualified", openapi3.NewSchemaRef("", s)); err != nil {
			t.Fatal(err)
		}
		wire, err := r.JSON(t.Context())
		if (err == nil) != accept || accept && !bytes.Contains(wire, []byte(`"$id":"urn:thinkgo:fixture:amount"`)) {
			t.Fatalf("现代方言条件或嵌套资源未保留：%v", err)
		}
	}
}
