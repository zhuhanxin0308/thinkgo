//go:build !goexperiment.jsonv2

package context

import (
	"encoding/json"
	"testing"
	"time"
)

type privateBilling struct{ Internal string }

// 旧版编码器忽略 format，但仍读取其后独立的省略选项。
func TestJSONTimeLegacyFormatKeepsFollowingOmission(t *testing.T) {
	type order struct {
		*privateTimes
		Lines []any `json:"lines,format:emitempty,omitempty"`
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	assertJSONTimeResponses(t, order{&privateTimes{at}, nil}, order{&privateTimes{at.UTC()}, nil})
}

type privateShipping struct{}

func (*privateBilling) MarshalJSON() ([]byte, error)  { return []byte("true"), nil }
func (*privateShipping) MarshalJSON() ([]byte, error) { return []byte("true"), nil }

func TestJSONTimeProjectionDoesNotOpenInaccessibleLegacyEncoder(t *testing.T) {
	type order struct {
		*privateTimes
		*privateBilling  `json:"bill"`
		*privateShipping `json:"-"`
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	input := order{&privateTimes{at}, &privateBilling{"内部参考号"}, nil}
	// 旧标准库对这一不可访问方法报告反射异常。编码视图同样不能打开业务编码器。
	encode := func(v any) (data []byte, failed bool) {
		defer func() {
			if recover() != nil {
				failed = true
			}
		}()
		wire, err := json.Marshal(v)
		return wire, err != nil
	}
	if wire, failed := encode(input); !failed {
		t.Fatalf("原生编码意外成功：%s", wire)
	}
	if wire, failed := encode(NormalizeJSONTimes(input)); !failed {
		t.Fatalf("业务编码器的内部字段出现在输出中：%s", wire)
	}
}
