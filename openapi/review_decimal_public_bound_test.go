package openapi_test

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
)

// TestReviewZeroDefaultBelowPositiveDecimalMinimum 验证文档中的零默认值不能通过严格为正的下界。
func TestReviewZeroDefaultBelowPositiveDecimalMinimum(t *testing.T) {
	for _, minimum := range []json.Number{"1e-8192", "1e-1000001"} {
		t.Run(minimum.String(), func(t *testing.T) {
			registry, err := openapi.NewRegistry(openapi3.Info{Title: "计量", Version: "1"})
			if err != nil {
				t.Fatal(err)
			}
			measurement := openapi3.NewFloat64Schema().WithDefault(json.Number("0"))
			measurement.Extensions = map[string]any{"minimum": minimum}
			if err := registry.AddSchema("Measurement", openapi3.NewSchemaRef("", measurement)); err != nil {
				t.Fatalf("无法注册下界：%v", err)
			}
			if _, err := registry.JSON(t.Context()); !errors.Is(err, openapi.ErrInvalidDocument) {
				t.Fatalf("零默认值低于正下界，文档仍被接受：%v", err)
			}
		})
	}
}
