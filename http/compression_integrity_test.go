package http

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"weak"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

// TestCompressionPreservesDigest 验证各算法和提交路径保持摘要覆盖的实际发送字节。
func TestCompressionPreservesDigest(t *testing.T) {
	payload := []byte(strings.Repeat(`{"order":42}`, 32))
	sum := sha256.Sum256(payload)
	digest := "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
	for _, algorithm := range []string{"identity", "gzip", "deflate", "br", "zstd"} {
		for _, header := range []string{"Content-Digest", "Repr-Digest"} {
			for _, mode := range []string{"写入", "关闭", "刷新", "框架响应"} {
				t.Run(algorithm+"/"+header+"/"+mode, func(t *testing.T) {
					request := httptest.NewRequest(http.MethodGet, "http://example.com/orders", nil)
					request.Header.Set("Accept-Encoding", algorithm)
					recorder := httptest.NewRecorder()
					threshold := len(payload) + 1
					if mode == "写入" || mode == "框架响应" {
						threshold = 1
					}
					writer := NewCompressionResponseWriter(recorder, request, threshold, nil)
					writer.Header().Set("Content-Type", "application/json")
					writer.Header().Set(header, digest)
					if mode == "框架响应" {
						response := fwcontext.NewResponse().ContentType("application/json", "utf-8").Header(header, digest).Content(payload)
						if err := response.Send(writer); err != nil {
							t.Fatal(err)
						}
					} else if _, err := writer.Write(payload); err != nil {
						t.Fatal(err)
					}
					if mode == "刷新" {
						if err := writer.flushResponse(); err != nil {
							t.Fatal(err)
						}
					}
					if err := writer.Close(); err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(recorder.Body.Bytes(), payload) || recorder.Header().Get(header) != digest || recorder.Header().Get("Content-Encoding") != "" {
						t.Fatalf("摘要与实际发送的表示不一致: status=%d headers=%v", recorder.Code, recorder.Header())
					}
				})
			}
		}
	}
}

// TestCompressionRejectsUnavailableVerifiedRepresentation 无可接受的原表示时拒绝发送并清除原摘要。
func TestCompressionRejectsUnavailableVerifiedRepresentation(t *testing.T) {
	const payload = `{"order":42}`
	for _, mode := range []string{"写入", "关闭", "刷新"} {
		t.Run(mode, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "http://example.com/orders", nil)
			request.Header.Set("Accept-Encoding", "gzip, identity;q=0")
			recorder := httptest.NewRecorder()
			threshold := len(payload) + 1
			if mode == "写入" {
				threshold = 1
			}
			writer := NewCompressionResponseWriter(recorder, request, threshold, nil)
			writer.Header().Set("Content-Type", "application/json")
			writer.Header().Set("Trailer", "Content-Digest, Repr-Digest, ETag")
			for _, name := range []string{"Content-Digest", "Repr-Digest", "ETag"} {
				writer.Header().Set(name, "sha-256=:fixture:")
				writer.Header()[http.TrailerPrefix+name] = []string{"sha-256=:fixture:"}
			}
			if _, err := writer.Write([]byte(payload)); err != nil {
				t.Fatal(err)
			}
			if mode == "刷新" {
				if err := writer.flushResponse(); err != nil {
					t.Fatal(err)
				}
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			if recorder.Code != http.StatusNotAcceptable || recorder.Body.Len() != 0 {
				t.Fatalf("拒绝表示仍携带原实体: status=%d body=%q", recorder.Code, recorder.Body.String())
			}
			for _, name := range []string{"Content-Digest", "Repr-Digest", "ETag", "Trailer"} {
				if recorder.Header().Get(name) != "" || len(recorder.Header()[http.TrailerPrefix+name]) != 0 {
					t.Fatalf("拒绝表示仍携带原验证信息 %s: %v", name, recorder.Header())
				}
			}
		})
	}
}

// TestCompressionPreservesDeclaredDigestTrailers 验证摘要尚未生成时，声明的尾部字段也能阻止表示变换。
func TestCompressionPreservesDeclaredDigestTrailers(t *testing.T) {
	const payload = "完整的业务响应正文"
	sum := sha256.Sum256([]byte(payload))
	digest := "sha-256=:" + base64.StdEncoding.EncodeToString(sum[:]) + ":"
	for _, name := range []string{"Content-Digest", "Repr-Digest"} {
		t.Run(name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "http://example.com/orders", nil)
			request.Header.Set("Accept-Encoding", "gzip")
			recorder := httptest.NewRecorder()
			writer := NewCompressionResponseWriter(recorder, request, 1, nil)
			writer.Header().Set("Trailer", name)
			if _, err := writer.Write([]byte(payload)); err != nil {
				t.Fatal(err)
			}
			writer.Header().Set(name, digest)
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			result := recorder.Result()
			defer result.Body.Close()
			if recorder.Body.String() != payload || result.Trailer.Get(name) != digest || result.Header.Get("Content-Encoding") != "" {
				t.Fatalf("尾部摘要与发送实体不一致: header=%v trailer=%v body=%q", result.Header, result.Trailer, recorder.Body.String())
			}
		})
	}
}

// TestCompressionKeepsBodylessRepresentationDigest 保留 HEAD 和 304 指向所选表示的摘要。
func TestCompressionKeepsBodylessRepresentationDigest(t *testing.T) {
	for _, test := range []struct {
		method string
		status int
	}{{http.MethodHead, http.StatusOK}, {http.MethodGet, http.StatusNotModified}} {
		request := httptest.NewRequest(test.method, "http://example.com/orders", nil)
		request.Header.Set("Accept-Encoding", "gzip, identity;q=0")
		recorder := httptest.NewRecorder()
		writer := NewCompressionResponseWriter(recorder, request, 1, nil)
		writer.Header().Set("Repr-Digest", "sha-256=:fixture:")
		writer.WriteHeader(test.status)
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		if recorder.Code != test.status || recorder.Header().Get("Repr-Digest") != "sha-256=:fixture:" || recorder.Body.Len() != 0 {
			t.Fatalf("无正文响应丢失表示摘要: status=%d headers=%v", recorder.Code, recorder.Header())
		}
	}
}

// TestCompressionPoolDoesNotRetainBorrowedWriter 用弱引用验证空池不会继续拥有已经借出的压缩器。
func TestCompressionPoolDoesNotRetainBorrowedWriter(t *testing.T) {
	pool := &compressionWriterPool{}
	borrow := func() weak.Pointer[pooledCompressionWriter] {
		writer := &pooledCompressionWriter{}
		reference := weak.Make(writer)
		pool.Put(writer)
		if got := pool.Get(); got != writer {
			t.Fatal("池没有返回最后归还的压缩器")
		}
		return reference
	}
	reference := borrow()
	runtime.GC()
	if reference.Value() != nil {
		t.Fatal("空池仍保留借出对象，失败关闭后该对象不能回收")
	}
	runtime.KeepAlive(pool)
}
