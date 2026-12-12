package mongo

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestMongoCursorPreservesEmptyBinaryAndSubtype(t *testing.T) {
	for _, asSlice := range []bool{false, true} {
		for _, method := range []string{"Select", "SelectEach", "Query.Select", "Query.Each"} {
			document := bson.D{
				{Key: "absent", Value: nil},
				{Key: "empty", Value: bson.Binary{Data: []byte{}}},
				{Key: "nested", Value: bson.A{bson.D{{Key: "binary", Value: bson.Binary{Subtype: 0x80, Data: []byte{1, 2}}}}}},
			}
			client := newMongoMockConnectionWithOptions(t, options.Client().SetBSONOptions(&options.BSONOptions{BinaryAsSlice: asSlice}),
				mongoMockCursorResponse("app.orders", document, document))
			client = NewConnectionWithDefaultBSON(client.Client, client.Database, client.OperationTimeout)
			request := newSelectRequest("orders", "", mustTestPredicate(t, nil, nil), "_id", "", 0, 0, nil)
			var rows []map[string]any
			var err error
			collect := func(row map[string]any) bool {
				rows = append(rows, row)
				return true
			}
			query := db.NewDB(client).Table("orders").WithContext(t.Context())
			switch method {
			case "Select":
				rows, err = client.Select(t.Context(), request)
			case "SelectEach":
				err = client.SelectEach(t.Context(), request, collect)
			case "Query.Select":
				rows, err = query.Select()
			case "Query.Each":
				err = query.Each(collect)
			}
			if err != nil || len(rows) != 2 {
				t.Fatalf("读取二进制行失败：%v, %v", rows, err)
			}
			for i, row := range rows {
				var empty []byte
				switch v := row["empty"].(type) {
				case []byte:
					if !asSlice {
						t.Error("默认 BSON 类型发生改变")
					}
					empty = v
				case bson.Binary:
					if asSlice || v.Subtype != 0 {
						t.Error("BSON 类型或子类型错误")
					}
					empty = v.Data
				}
				if row["absent"] != nil || empty == nil || len(empty) != 0 {
					t.Errorf("空二进制与 NULL 混淆，切片模式=%v，入口=%s", asSlice, method)
				}
				item := row["nested"].([]any)[0].(map[string]any)["binary"].(bson.Binary)
				if item.Subtype != 0x80 || !bytes.Equal(item.Data, []byte{1, 2}) {
					t.Fatalf("第 %d 行复用了上一行的二进制或丢失子类型：%v", i, item)
				}
				item.Data[0]++
			}
		}
	}
}

func TestMongoCustomDecoderKeepsResultBinaryIsolated(t *testing.T) {
	shared := []byte{4, 2}
	registry := bson.NewRegistry()
	registry.RegisterTypeDecoder(reflect.TypeFor[bson.Binary](), bson.ValueDecoderFunc(func(_ bson.DecodeContext, reader bson.ValueReader, value reflect.Value) error {
		_, subtype, err := reader.ReadBinary()
		if err == nil {
			value.Set(reflect.ValueOf(bson.Binary{Subtype: subtype, Data: shared}))
		}
		return err
	}))
	document := bson.D{{Key: "values", Value: bson.A{bson.Binary{Data: []byte{1}}}}}
	request := newSelectRequest("orders", "", mustTestPredicate(t, nil, nil), "_id", "", 0, 0, nil)
	for _, mode := range []string{"注入", "替换", "回调中恢复客户端"} {
		connection := newMongoMockConnectionWithOptions(t, options.Client().SetRegistry(registry),
			mongoMockCursorResponse("app.orders", document, document))
		original := newMongoMockConnection(t)
		if mode != "注入" {
			replaced := NewConnectionWithDefaultBSON(original.Client, original.Database, 0)
			replaced.Client = connection.Client
			connection = replaced
		}
		var rows []map[string]any
		err := connection.SelectEach(t.Context(), request, func(row map[string]any) bool {
			rows = append(rows, row)
			if mode == "回调中恢复客户端" {
				connection.Client = original.Client
			}
			return true
		})
		if err != nil || len(rows) != 2 {
			t.Fatalf("自定义解码读取失败：%d, %v", len(rows), err)
		}
		for _, row := range rows {
			payload := row["values"].([]any)[0].(bson.Binary).Data
			if !bytes.Equal(payload, []byte{4, 2}) {
				t.Fatalf("其他行修改了自定义解码结果：%v", payload)
			}
			payload[0]++
		}
		if shared[0] != 4 {
			t.Fatal("行结果泄漏了自定义解码器的缓冲区")
		}
	}
}

func TestBorrowedMongoBinaryKeepsNilAndEmpty(t *testing.T) {
	for _, input := range [][]byte{nil, {}, {1}} {
		output := normalizeMongoValue(input).([]byte)
		binary := normalizeMongoValue(bson.Binary{Subtype: 0x80, Data: input}).(bson.Binary)
		if (input == nil) != (output == nil) || (input == nil) != (binary.Data == nil) || binary.Subtype != 0x80 {
			t.Fatalf("借用数据的空值语义或子类型改变：%#v，%#v", output, binary)
		}
		if len(input) > 0 && (&input[0] == &output[0] || &input[0] == &binary.Data[0]) {
			t.Fatal("返回了外部可修改的二进制")
		}
	}
}

func TestMongoCustomDocumentDecoderMayReuseMap(t *testing.T) {
	for _, stream := range []bool{false, true} {
		registry := bson.NewRegistry()
		typ := reflect.TypeFor[bson.M]()
		decoder, err := registry.LookupDecoder(typ)
		if err != nil {
			t.Fatal(err)
		}
		shared := make(bson.M)
		registry.RegisterTypeDecoder(typ, bson.ValueDecoderFunc(func(ctx bson.DecodeContext, reader bson.ValueReader, dest reflect.Value) error {
			clear(shared)
			dest.Set(reflect.ValueOf(shared))
			return decoder.DecodeValue(ctx, reader, dest)
		}))
		firstID, secondID := bson.NewObjectID(), bson.NewObjectID()
		first := bson.D{{Key: "_id", Value: firstID}, {Key: "payload", Value: bson.Binary{Data: []byte{1}}}}
		second := bson.D{{Key: "_id", Value: secondID}, {Key: "payload", Value: bson.Binary{Data: []byte{2}}}}
		connection := newMongoMockConnectionWithOptions(t, options.Client().SetRegistry(registry), mongoMockCursorResponse("app.orders", first, second))
		request := newSelectRequest("orders", "", mustTestPredicate(t, nil, nil), "_id", "", 0, 0, nil, "id")
		var rows []map[string]any
		if stream {
			err = connection.SelectEach(t.Context(), request, func(row map[string]any) bool {
				rows = append(rows, row)
				return true
			})
		} else {
			rows, err = connection.Select(t.Context(), request)
		}
		if err != nil || len(rows) != 2 {
			t.Fatalf("自定义文档解码失败：行数 %d，错误 %v", len(rows), err)
		}
		for index, id := range []bson.ObjectID{firstID, secondID} {
			if rows[index]["id"] != id.Hex() || rows[index]["payload"].(bson.Binary).Data[0] != byte(index+1) {
				t.Errorf("第 %d 行在后续解码中被覆盖：%v", index, rows[index])
			}
		}
		rows[1]["payload"].(bson.Binary).Data[0]++
		if shared["_id"] != secondID || shared["id"] != nil || shared["payload"].(bson.Binary).Data[0] != 2 {
			t.Errorf("框架行规范化改写了外部解码器的文档：%v", shared)
		}
	}
}

func BenchmarkMongoDecodedBinaryNormalization(b *testing.B) {
	const payloadSize = 1 << 20
	raw, err := bson.Marshal(bson.M{"payload": bson.Binary{Data: make([]byte, payloadSize)}})
	if err != nil {
		b.Fatal(err)
	}
	for _, test := range []struct {
		name  string
		owned bool
	}{{"borrowed", false}, {"default", true}} {
		b.Run(test.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var decoded bson.M
				if err := bson.Unmarshal(raw, &decoded); err != nil {
					b.Fatal(err)
				}
				data := decoded["payload"].(bson.Binary).Data
				result := mongoResultNormalizer{ownedDecoded: test.owned}.document(decoded, decoded, "_id", "_id")
				normalized := result["payload"].(bson.Binary).Data
				if len(normalized) != payloadSize || (&data[0] == &normalized[0]) != test.owned {
					b.Fatal("二进制所有权与解码路径不一致")
				}
			}
		})
	}
}
