package http

import (
	"crypto/sha256"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestCompressionRejectedLateDigestOnWire 验证流式业务在提交后才生成的摘要不会出现在空 406 的尾部。
func TestCompressionRejectedLateDigestOnWire(t *testing.T) {
	const body = "实际业务正文"
	sum := sha256.Sum256([]byte(body))
	digest := "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
	app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": true, "min_size": 1})
	router := mustHTTPRoute(t, app)
	_, err := router.Get("/test", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Trailer", "Content-Digest")
		if _, err := io.WriteString(w, body); err != nil {
			t.Error(err)
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
		}
		w.Header().Set(http.TrailerPrefix+"Content-Digest", digest)
	}))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(newTestHTTPHandler(t, app))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	request, err := http.NewRequest(http.MethodGet, server.URL+"/test", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Accept-Encoding", "gzip, identity;q=0")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(response.Body)
	if err != nil || response.ProtoMajor != 2 || response.StatusCode != http.StatusNotAcceptable || len(payload) != 0 {
		t.Fatalf("HTTP/2 协商结果错误: %s %d %q %v", response.Proto, response.StatusCode, payload, err)
	}
	if got := response.Trailer.Get("Content-Digest"); got != "" {
		t.Fatalf("空 406 通过 HTTP/2 尾字段发出了原业务正文摘要 %q", got)
	}
}

// TestCompressionRejectedLateValidatorsOnFinish 覆盖正常完成及异常丢弃两个终态。
func TestCompressionRejectedLateValidatorsOnFinish(t *testing.T) {
	for _, abort := range []bool{false, true} {
		request := httptest.NewRequest(http.MethodGet, "http://example.com/orders", nil)
		request.Header.Set("Accept-Encoding", "gzip, identity;q=0")
		recorder := httptest.NewRecorder()
		writer := NewCompressionResponseWriter(recorder, request, 1, nil)
		writer.Header().Set("Trailer", "Content-Digest, Repr-Digest, ETag")
		if _, err := io.WriteString(writer, "业务正文"); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"Content-Digest", "Repr-Digest", "ETag"} {
			writer.Header().Set(http.TrailerPrefix+name, "原表示验证信息")
		}
		if abort {
			writer.Abort()
		} else if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		if recorder.Code != http.StatusNotAcceptable || recorder.Body.Len() != 0 {
			t.Fatalf("拒绝响应终态错误: %d %q", recorder.Code, recorder.Body.String())
		}
		for name := range recorder.Header() {
			if strings.HasPrefix(name, http.TrailerPrefix) {
				t.Fatalf("abort=%v 收尾后仍保留晚写验证信息: %v", abort, recorder.Header())
			}
		}
	}
}
