//go:build goexperiment.jsonv2

package binding

import (
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"reflect"
	"testing"
)

type dynamicStatus int

func (value *dynamicStatus) MarshalJSONTo(enc *jsontext.Encoder) error {
	if *value == 0 {
		return errors.ErrUnsupported
	}
	return enc.WriteToken(jsontext.String("active"))
}

// 流式编码器可按实际值放弃接管，注册不能预先调用它来猜测类型。
func TestStreamScalarMethodOnlyRejectsEffectiveReceiver(t *testing.T) {
	input := reflect.TypeFor[Input]()
	for _, typ := range []reflect.Type{reflect.TypeFor[dynamicStatus](), reflect.TypeFor[map[string]dynamicStatus]()} {
		if _, _, err := Operation(input, typ, "status", http.StatusOK); err != nil {
			t.Errorf("%s 的值不可寻址，实际编码可推导：%v", typ, err)
		}
	}
	for _, typ := range []reflect.Type{reflect.TypeFor[*dynamicStatus](), reflect.TypeFor[[]dynamicStatus]()} {
		if _, _, err := Operation(input, typ, "status", http.StatusOK); !errors.Is(err, ErrDefinition) {
			t.Errorf("流式编码器决定 %s 的输出形状，注册应明确失败：%v", typ, err)
		}
	}
}
