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

type paymentWithExactMinimum struct {
	Amount float64 `json:"amount" validate:"min:9007199254740993"`
}

func TestTypedRegistrationReusesEquivalentExactBounds(t *testing.T) {
	_, schemas, err := binding.Operation(reflect.TypeFor[paymentWithExactMinimum](), reflect.TypeFor[string](), "pay", http.StatusOK)
	if err != nil {
		t.Fatal(err)
	}
	for _, literal := range []string{"9007199254740993", "9007199254740993.0", "9.007199254740993e15", "9007199254740994"} {
		t.Run(literal, func(t *testing.T) {
			r, err := openapi.NewRegistry(openapi3.Info{Title: "付款", Version: "1"})
			if err != nil {
				t.Fatal(err)
			}
			var definitions openapi3.Schemas
			if err := json.Unmarshal(schemas, &definitions); err != nil {
				t.Fatal(err)
			}
			for name, s := range definitions {
				p := s.Value.Properties["amount"].Value
				if p.Min == nil || p.Extensions["x-thinkgo-validation"] != "min:9007199254740993" {
					t.Fatal("校验定义与来源不一致")
				}
				// 使用公开扩展保存精确边界，其他 DTO 属性和规则原文全部复用生成器结果。
				p.Min = nil
				p.Extensions["minimum"] = json.Number(literal)
				if err := r.AddSchema(name, s); err != nil {
					t.Fatal(err)
				}
			}
			err = openapi.RegisterTyped[paymentWithExactMinimum, string](r, http.MethodPost, "/pay", "pay", http.StatusOK)
			if literal == "9007199254740994" {
				if !errors.Is(err, openapi.ErrDuplicateOperation) {
					t.Fatalf("确实不同的下界必须冲突：%v", err)
				}
			} else if err != nil {
				t.Fatalf("数学上相同的下界无法复用：%s，%v", literal, err)
			} else {
				wire, err := r.JSON(t.Context())
				if err != nil || !bytes.Contains(wire, []byte(`"minimum":`+literal+`}`)) && !bytes.Contains(wire, []byte(`"minimum":`+literal+`,`)) {
					t.Fatalf("复用组件后应保留首先登记的十进制表示：%s，%v", wire, err)
				}
			}
		})
	}
}
