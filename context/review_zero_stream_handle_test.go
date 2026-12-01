//go:build goexperiment.jsonv2

package context_test

import (
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"testing"
	"time"

	think "github.com/zhuhanxin0308/thinkgo/v3/context"
)

type zeroSignedReceiptReview struct {
	self  *zeroSignedReceiptReview
	seen  int
	zeros int
}

func (r *zeroSignedReceiptReview) IsZero() bool {
	r.zeros++
	return false
}

func (r *zeroSignedReceiptReview) MarshalJSONTo(e *jsontext.Encoder) error {
	r.seen++
	if r.self != r {
		return errors.New("签名句柄不是签发时登记的接收者")
	}
	return e.WriteToken(jsontext.String("原始签名"))
}

// 字段可独立指定是否执行省略判断；方法集的增加不应替换流式签名句柄。
func TestReviewStreamHandleWithZeroUsesRegisteredIdentity(t *testing.T) {
	type dispatch struct{ At time.Time }
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	for _, omit := range []bool{false, true} {
		makeDoc := func(at time.Time) (any, *zeroSignedReceiptReview) {
			r := new(zeroSignedReceiptReview)
			r.self = r
			if omit {
				return &struct {
					*dispatch
					Signed *zeroSignedReceiptReview `json:"signed,omitzero"`
				}{&dispatch{at}, r}, r
			}
			return &struct {
				*dispatch
				Signed *zeroSignedReceiptReview `json:"signed"`
			}{&dispatch{at}, r}, r
		}
		native, control := makeDoc(at.UTC())
		if _, err := json.Marshal(native); err != nil || control.seen != 1 || (control.zeros == 1) != omit {
			t.Fatalf("原生对照不成立：%+v，%v", control, err)
		}
		for _, encode := range []func(any) *think.Response{
			func(v any) *think.Response { return think.NewResponse().Json(v) },
			func(v any) *think.Response { return think.NewResponse().Jsonp("receive", v) },
		} {
			doc, receipt := makeDoc(at)
			response := encode(doc)
			if response.Error() != nil || receipt.seen != 1 || receipt.zeros != control.zeros {
				t.Errorf("omitzero=%v，响应=%s，错误=%v，原始编码次数=%d，省略次数=%d", omit, response.GetBody(), response.Error(), receipt.seen, receipt.zeros)
			}
		}
	}
}
