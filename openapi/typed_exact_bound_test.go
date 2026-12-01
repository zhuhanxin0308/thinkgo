package openapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/binding"
)

// 通过同一 DTO 的运行时定义和文档注册，检查大整数边界、科学计数以及引用组件内的默认值。
func TestTypedRegistryRetainsExactValidatedBounds(t *testing.T) {
	type amountInput struct {
		Amount int64   `json:"amount" validate:"gt:9007199254740992" default:"9007199254740993"`
		Higher float64 `json:"higher" validate:"max:1e400"`
	}
	input := reflect.TypeFor[amountInput]()
	if err := binding.ValidateType(input); err != nil {
		t.Fatal(err)
	}
	for _, opts := range [][]RegistryOption{nil, {WithValidationRules(false)}} {
		registry, err := NewRegistry(openapi3.Info{Title: "金额", Version: "1"}, opts...)
		if err != nil {
			t.Fatal(err)
		}
		if err := RegisterTyped[amountInput, string](registry, http.MethodPost, "/amount", "amount", http.StatusOK); err != nil {
			t.Fatalf("合法的精确边界不能注册：%v", err)
		}
		encoded, err := registry.JSON(t.Context())
		if err != nil {
			t.Fatalf("合法的默认金额未通过精确边界：%v", err)
		}
		decoder := json.NewDecoder(bytes.NewReader(encoded))
		decoder.UseNumber()
		var doc map[string]any
		if err := decoder.Decode(&doc); err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		for _, component := range schemaObject(schemaObject(doc["components"])["schemas"]) {
			properties := schemaObject(schemaObject(component)["properties"])
			if properties["amount"] != nil {
				fields = properties
			}
		}
		amount := schemaObject(fields["amount"])
		if amount["exclusiveMinimum"] != json.Number("9007199254740992") || amount["default"] != json.Number("9007199254740993") || amount["maximum"] != json.Number("9223372036854775807") {
			t.Fatalf("金额精度丢失：%v", amount)
		}
		if high := schemaObject(fields["higher"])["maximum"]; high != json.Number("1e400") {
			t.Fatalf("科学计数边界丢失：%v", high)
		}
	}
}
