package context

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

type contentHeadWriter struct{ *httptest.ResponseRecorder }

func (*contentHeadWriter) BodySuppressed() bool { return true }

func TestResponseContentBytesKeepsOwnershipAndMetadata(t *testing.T) {
	for _, html := range []bool{false, true} {
		for _, input := range [][]byte{nil, {}, {0, 0x80, 0xff, 'x'}} {
			for _, head := range []bool{false, true} {
				original := append([]byte(nil), input...)
				want := append([]byte(nil), original...)
				response := NewResponse().Data("retained data").Chunk([][]byte{[]byte("obsolete")})
				wantType := "application/x-report"
				if html {
					response.HTML(original)
					wantType = defaultResponseContentType
				} else {
					response.Header("Content-Type", wantType).Content(original)
				}
				if len(original) > 0 {
					original[0]++
					copyOfBody := response.GetBody()
					copyOfBody[0]++
				}
				if !bytes.Equal(response.GetBody(), want) || response.body == nil || response.GetData() != "retained data" {
					t.Fatalf("Content/HTML 必须独占正文并保留既有原始数据：body=%v data=%v", response.GetBody(), response.GetData())
				}
				recorder := httptest.NewRecorder()
				var writer http.ResponseWriter = recorder
				if head {
					writer = &contentHeadWriter{recorder}
				}
				if err := response.Send(writer); err != nil || recorder.Header().Get("Content-Type") != wantType {
					t.Fatalf("字节内容类型或发送失败：headers=%v err=%v", recorder.Header(), err)
				}
				if head {
					if recorder.Body.Len() != 0 || recorder.Header().Get("Content-Length") != strconv.Itoa(len(want)) {
						t.Fatalf("HEAD 应保留空字节及不透明字节的长度：headers=%v body=%v", recorder.Header(), recorder.Body.Bytes())
					}
				} else if !bytes.Equal(recorder.Body.Bytes(), want) {
					t.Fatalf("正文不应被重新编码：got=%v want=%v", recorder.Body.Bytes(), want)
				}
			}
		}
	}
}

func BenchmarkResponseContentBytes(b *testing.B) {
	for _, size := range []int{1 << 10, 1 << 20} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			payload := make([]byte, size)
			b.ReportAllocs()
			b.SetBytes(int64(size))
			for b.Loop() {
				responseAllocationSink = NewResponse().Content(payload)
			}
		})
	}
}
