package context

import (
	"bufio"
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestResponseHeadersPreserveOpaqueBytes(t *testing.T) {
	for octet := 0x80; octet <= 0xff; octet++ {
		value := string([]byte{'"', byte(octet), '"'})
		values := []string{value, "second-" + value, "中文\t" + value}
		response := NewResponse().ETag(value).Header(http.Header{"X-Opaque": values[:2]}).AddHeader("X-Opaque", values[2])
		if response.Error() != nil || response.GetHeader("ETag") != value || !reflect.DeepEqual(response.Headers().Values("X-Opaque"), values) {
			t.Fatalf("合法不透明头值发生字节变化：octet=%x header=%v err=%v", octet, response.Headers(), response.Error())
		}
		recorder := httptest.NewRecorder()
		if err := response.Send(recorder); err != nil {
			t.Fatal(err)
		}
		var wire bytes.Buffer
		result := recorder.Result()
		if err := result.Write(&wire); err != nil {
			t.Fatal(err)
		}
		_ = result.Body.Close()
		decoded, err := http.ReadResponse(bufio.NewReader(&wire), nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = decoded.Body.Close()
		if decoded.Header.Get("ETag") != value || !reflect.DeepEqual(decoded.Header.Values("X-Opaque"), values) {
			t.Fatalf("实际发送和解析必须逐字节保留头值：octet=%x headers=%v", octet, decoded.Header)
		}
	}
}

func TestResponseHeadersStillRejectASCIIControls(t *testing.T) {
	for octet := 0; octet <= 0x7f; octet++ {
		if octet >= 0x20 && octet != 0x7f || octet == '\t' {
			continue
		}
		response := NewResponse().Header("X-Safe", "previous").Header("X-Safe", "left"+string(byte(octet))+"right")
		if !errors.Is(response.Error(), ErrInvalidResponseHeader) || response.GetHeader("X-Safe") != "previous" {
			t.Fatalf("控制字节必须拒绝，不能覆盖原值：octet=%x err=%v", octet, response.Error())
		}
	}
}
