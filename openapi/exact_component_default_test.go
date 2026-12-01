package openapi_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/binding"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
)

type invoiceWithDefault struct {
	Amount int64 `json:"amount" default:"7"`
}

func TestTypedRegistrationKeepsEquivalentNumericDefault(t *testing.T) {
	_, source, err := binding.Operation(reflect.TypeFor[invoiceWithDefault](), reflect.TypeFor[string](), "invoice", http.StatusOK)
	if err != nil {
		t.Fatal(err)
	}
	var bounds map[string]struct {
		Properties map[string]struct {
			Minimum json.Number
			Maximum json.Number
		}
	}
	if err := json.Unmarshal(source, &bounds); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"7", "7.0", "7e0", "8"} {
		t.Run(text, func(t *testing.T) {
			r, err := openapi.NewRegistry(openapi3.Info{Title: "发票", Version: "1"})
			if err != nil {
				t.Fatal(err)
			}
			var schemas openapi3.Schemas
			if err := json.Unmarshal(source, &schemas); err != nil {
				t.Fatal(err)
			}
			for name, schema := range schemas {
				// 文档库的指针边界是 float64，先从同一份绑定器原文恢复 int64 上下界。
				property := schema.Value.Properties["amount"].Value
				property.Min, property.Max = nil, nil
				raw := bounds[name].Properties["amount"]
				property.Extensions = map[string]any{"minimum": raw.Minimum, "maximum": raw.Maximum}
				property.Default = json.Number(text)
				if err := r.AddSchema(name, schema); err != nil {
					t.Fatal(err)
				}
			}
			err = openapi.RegisterTyped[invoiceWithDefault, string](r, http.MethodPost, "/invoice", "invoice", http.StatusOK)
			if text == "8" {
				if !errors.Is(err, openapi.ErrDuplicateOperation) {
					t.Fatalf("不同默认值应报告冲突：%v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("等价的数字默认值应共用同一组件：%v", err)
			}
			wire, err := r.JSON(t.Context())
			if err != nil || !bytes.Contains(wire, []byte(`"default":`+text)) {
				t.Fatalf("首次登记的原文未保留：%v，%s", err, wire)
			}
		})
	}
}
