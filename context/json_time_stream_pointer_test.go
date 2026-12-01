//go:build goexperiment.jsonv2

package context

import (
	"encoding/json/jsontext"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

type privateInvoiceStream struct {
	*privateTimes
	mode   string
	called func(string)
}

func (v *privateInvoiceStream) MarshalJSONTo(e *jsontext.Encoder) error {
	v.called(string(e.StackPointer()))
	switch v.mode {
	case "opaque":
		return e.WriteToken(jsontext.String(v.At.Format(time.DateOnly)))
	case "partial":
		if err := e.WriteToken(jsontext.BeginObject); err != nil {
			return err
		}
	case "written":
		if err := e.WriteToken(jsontext.String("半成品")); err != nil {
			return err
		}
	}
	return errors.ErrUnsupported
}

// 业务可能用多级指针表达可选付款资料；只有真正未写入任何 token 的编码器能回退到公开字段。
func TestJSONTimeNestedPointersKeepStreamingDispatch(t *testing.T) {
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("当地", 8*60*60))
	for _, wrap := range []struct {
		name string
		make func(*privateInvoiceStream) any
	}{
		{"双层", func(v *privateInvoiceStream) any { return &v }},
		{"三层", func(v *privateInvoiceStream) any { ptr := &v; return &ptr }},
		{"指向接口", func(v *privateInvoiceStream) any { var inner any = &v; return &inner }},
	} {
		for _, mode := range []string{"opaque", "fallback", "partial", "written"} {
			t.Run(wrap.name+"/"+mode, func(t *testing.T) {
				var paths []string
				v := &privateInvoiceStream{&privateTimes{at}, mode, func(path string) { paths = append(paths, path) }}
				request := struct{ Invoice any }{wrap.make(v)}
				for _, jsonp := range []bool{false, true} {
					paths = nil
					response := NewResponse()
					if jsonp {
						response.Jsonp("receive", request)
					} else {
						response.Json(request)
					}
					if len(paths) != 1 || paths[0] != "/Invoice" || v.At != at {
						t.Errorf("JSONP=%t，业务方法路径 %v，输入时间 %v", jsonp, paths, v.At)
					}
					switch mode {
					case "opaque", "fallback":
						want := `{"Invoice":"2026-07-25"}`
						if mode == "fallback" {
							want = `{"Invoice":{"when":"2026-07-24T16:30:00Z"}}`
						}
						if jsonp {
							want = "receive(" + want + ");"
						}
						if got := string(response.GetBody()); response.Error() != nil || got != want {
							t.Errorf("JSONP=%t，输出 %s，期望 %s，错误 %v", jsonp, got, want, response.Error())
						}
					default:
						body := string(response.GetBody())
						if !errors.Is(response.Error(), ErrResponseSerialization) || response.GetStatus() != http.StatusInternalServerError ||
							strings.Contains(body, "when") || strings.Contains(body, "半成品") {
							t.Errorf("JSONP=%t，部分写入后应返回序列化错误，实际 %d %v %s", jsonp, response.GetStatus(), response.Error(), body)
						}
					}
				}
			})
		}
	}
}
