package openapi_test

import (
	"encoding/json"
	"errors"
	"math"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
)

// 发布一组应用规则时，规则数组沿用随编译器内置的官方断言。另一个可选字段的超宽上限不应影响它。
func TestReviewWideCountKeepsBuiltinRuleResource(t *testing.T) {
	const schemaArray = "https://json-schema.org/draft/2020-12/meta/applicator#/$defs/schemaArray"
	for _, wide := range []bool{false, true} {
		for _, valid := range []bool{true, false} {
			r, err := openapi.NewRegistry(openapi3.Info{Title: "规则发布", Version: "1"})
			if err != nil {
				t.Fatal(err)
			}
			s := openapi3.NewObjectSchema()
			label := openapi3.NewStringSchema()
			if wide {
				limit := uint64(math.MaxUint64)
				label.MaxLength = &limit
			}
			s.Properties["label"] = openapi3.NewSchemaRef("", label)
			s.Properties["rules"] = openapi3.NewSchemaRef("", &openapi3.Schema{DynamicRef: schemaArray})
			s.Defs = openapi3.Schemas{"Note": openapi3.NewSchemaRef("", openapi3.NewStringSchema())}
			rules := []any{}
			if valid {
				rules = append(rules, true)
			}
			s.Default = map[string]any{"rules": rules, "id": json.Number("9007199254740993")}
			if err := r.AddSchema("Release", openapi3.NewSchemaRef("", s)); err != nil {
				t.Fatal(err)
			}
			_, err = r.JSON(t.Context())
			if valid && err != nil || !valid && !errors.Is(err, openapi.ErrInvalidDocument) {
				t.Errorf("有宽上限=%t，合法规则=%t，错误=%v", wide, valid, err)
			} else {
				t.Logf("有宽上限=%t，合法规则=%t，错误=%v", wide, valid, err)
			}
		}
	}
}
