package openapi

import (
	"encoding/json"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

// 方言 URI 的空片段不改变加载资源的身份；离线私有方言的既有回退也应保留。
func TestReviewExactAmountKeepsEmptyDialectFragment(t *testing.T) {
	for _, dialect := range []string{"urn:thinkgo:test:currency", "urn:thinkgo:test:currency#"} {
		for _, id := range []json.Number{"7", "9007199254740993"} {
			r, err := NewRegistry(openapi3.Info{Title: "付款", Version: "1"})
			if err != nil {
				t.Fatal(err)
			}
			amount := openapi3.NewIntegerSchema()
			amount.SchemaDialect = dialect
			amount.Example = id
			if err := r.AddSchema("Invoice", openapi3.NewSchemaRef("", amount)); err != nil {
				t.Fatal(err)
			}
			if _, err := r.JSON(t.Context()); err != nil {
				t.Errorf("方言 %q，付款编号 %s：%v", dialect, id, err)
			}
		}
	}
}
