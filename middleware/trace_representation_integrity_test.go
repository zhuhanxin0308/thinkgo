package middleware

import (
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/debug"
)

// TestTracePreservesVerifiedRepresentation 验证调试注入不能使业务实体的强标签或摘要失效。
func TestTracePreservesVerifiedRepresentation(t *testing.T) {
	const body = "<html><body>order summary</body></html>"
	sum := sha256.Sum256([]byte(body))
	digest := "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
	for _, mode := range []string{"html", "console"} {
		for _, item := range []struct {
			name, header, value string
			preserve            bool
		}{
			{"普通响应", "", "", false},
			{"弱标签", "ETag", `W/"order"`, false},
			{"强标签", "ETag", `"order"`, true},
			{"内容摘要", "Content-Digest", digest, true},
			{"表示摘要", "Repr-Digest", digest, true},
		} {
			t.Run(mode+"/"+item.name, func(t *testing.T) {
				trace := &Trace{Debug: &debug.Debug{Enabled: true}, Type: mode}
				response := trace.Handle(newLocalTraceRequest(http.MethodGet, "http://example.com/page"), func(*fwcontext.Request) *fwcontext.Response {
					response := fwcontext.NewResponse().ContentType("text/html", "utf-8").Content(body)
					if item.header != "" {
						response.Header(item.header, item.value)
					}
					return response
				})
				recorder := httptest.NewRecorder()
				if err := response.Send(recorder); err != nil {
					t.Fatal(err)
				}
				if item.preserve {
					if recorder.Body.String() != body || recorder.Header().Get(item.header) != item.value || recorder.Header().Get("Cache-Control") != "" {
						t.Fatalf("已验证的表示被调试注入改变: headers=%v body=%q", recorder.Header(), recorder.Body.String())
					}
				} else if !strings.Contains(recorder.Body.String(), "__thinkgo_debug__") {
					t.Fatal("没有强完整性约束的 HTML 丢失调试输出")
				}
			})
		}
	}
}
