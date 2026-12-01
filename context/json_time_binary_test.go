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
		bare := NormalizeJSONTimes(data).([]byte)
		if (bare == nil) != (data == nil) || !bytes.Equal(bare, data) || len(data) != 0 && &bare[0] != &data[0] {
			t.Fatal("无时间的字节切片应保留原值")
		}
		type document struct {
			Created time.Time       `json:"created"`
			Data    []byte          `json:"data"`
			Raw     json.RawMessage `json:"raw"`
		}
		source := document{time.Now(), data, json.RawMessage(`{"ok":true}`)}
		normalized := NormalizeJSONTimes(source).(document)
		if normalized.Created.Location() != time.UTC || (normalized.Data == nil) != (data == nil) || !bytes.Equal(normalized.Data, data) {
			t.Fatal("混合文档丢失时间、字节或空值语义")
		}
		want, err := json.Marshal(document{source.Created.UTC(), data, source.Raw})
		if err != nil || !bytes.Equal(NewResponse().Json(source).GetBody(), want) {
			t.Fatal("混合文档的 Base64 或原始 JSON 表示变化", err)
		}
		if len(data) > 0 {
			normalized.Data[0]++
			if data[0] != 0 {
				t.Fatal("规范化后的字节仍与输入共享")
			}
		}
	}
}

// BenchmarkJSONTimeBinary 对比只有二进制时的探测，以及有时间时必须保留的独立缓冲区复制。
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
					_ = NormalizeJSONTimes(value)
				}
			})
		}
	}
}
