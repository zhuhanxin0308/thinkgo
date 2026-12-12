package context

import (
	"bytes"
	"encoding/json"
	"strconv"
	"testing"
	"time"
)

func TestJSONTimeBinaryOwnership(t *testing.T) {
	for _, data := range [][]byte{nil, {}, {0, 255}} {
		bare, err := MarshalJSON(data)
		wantBare, nativeErr := json.Marshal(data)
		if err != nil || nativeErr != nil || !bytes.Equal(bare, wantBare) {
			t.Fatalf("字节切片的空值或 Base64 编码变化：%s，%s，%v，%v", bare, wantBare, err, nativeErr)
		}
		type document struct {
			Created time.Time       `json:"created"`
			Data    []byte          `json:"data"`
			Raw     json.RawMessage `json:"raw"`
		}
		source := document{time.Now(), data, json.RawMessage(`{"ok":true}`)}
		normalized, err := MarshalJSON(source)
		want, nativeErr := json.Marshal(document{source.Created.UTC(), data, source.Raw})
		if err != nil || nativeErr != nil || !bytes.Equal(normalized, want) || !bytes.Equal(NewResponse().Json(source).GetBody(), want) {
			t.Fatalf("混合文档的时间、Base64 或原始 JSON 表示变化：%s，%s，%v，%v", normalized, want, err, nativeErr)
		}
		if len(data) > 0 {
			data[0]++
			if !bytes.Equal(normalized, want) {
				t.Fatal("已编码的字节仍与输入共享")
			}
		}
	}
}

// BenchmarkJSONTimeBinary 对比纯字节与混合时间文档的完整编码成本。
func BenchmarkJSONTimeBinary(b *testing.B) {
	for _, size := range []int{1 << 10, 1 << 20} {
		data := make([]byte, size)
		for _, mixed := range []bool{false, true} {
			value := any(data)
			name := "仅字节"
			if mixed {
				value = struct {
					At   time.Time
					Data []byte
				}{time.Now(), data}
				name = "混合时间"
			}
			b.Run(name+"/"+strconv.Itoa(size), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := MarshalJSON(value); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
