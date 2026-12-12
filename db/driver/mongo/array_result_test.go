package mongo

import (
	"reflect"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestMongoArrayOwnershipAndEmptyShape(t *testing.T) {
	for _, owned := range []bool{false, true} {
		n := mongoResultNormalizer{ownedDecoded: owned}
		for _, input := range []any{bson.A(nil), []any(nil), bson.A{}, []any{}} {
			if row := n.value(input).([]any); row == nil || len(row) != 0 {
				t.Fatalf("数组的空值约定被改变：%#v", row)
			}
		}
		for _, named := range []bool{false, true} {
			input := []any{bson.DateTime(7)}
			var src any = input
			if named {
				src = bson.A(input)
			}
			out := n.value(src).([]any)
			if (&out[0] == &input[0]) != owned || out[0] != time.UnixMilli(7).UTC() {
				t.Fatalf("数组复用或时间转换错误：owned=%t named=%t: %v", owned, named, out)
			}
		}
	}
}

func TestMongoCursorArrayRowsStayIndependentAcrossBatches(t *testing.T) {
	for _, custom := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			when := bson.DateTime(7)
			sharedInner := []any{when}
			sharedOuter := bson.A{sharedInner}
			opts := options.Client()
			if custom {
				registry := bson.NewRegistry()
				registry.RegisterTypeDecoder(reflect.TypeFor[bson.A](), bson.ValueDecoderFunc(func(_ bson.DecodeContext, r bson.ValueReader, v reflect.Value) error {
					if err := r.Skip(); err != nil {
						return err
					}
					v.Set(reflect.ValueOf(sharedOuter))
					return nil
				}))
				opts.SetRegistry(registry)
			}
			doc := bson.D{{Key: "payload", Value: bson.A{bson.A{when}}}}
			first, next := mongoMockMultiBatchResponses("app.orders", []bson.D{doc}, []bson.D{doc})
			conn := newMongoMockConnectionWithOptions(t, opts, first, next)
			if !custom {
				conn = NewConnectionWithDefaultBSON(conn.Client, conn.Database, conn.OperationTimeout)
			}
			loc := time.FixedZone("app", 8*3600)
			conn.SetLocation(loc)
			request := newSelectRequest("orders", "", newPredicate(), "_id", "", 0, 0, nil)
			var rows []map[string]any
			var err error
			if stream {
				err = conn.SelectEach(t.Context(), request, func(row map[string]any) bool {
					rows = append(rows, row)
					return true
				})
			} else {
				rows, err = conn.Select(t.Context(), request)
			}
			if err != nil || len(rows) != 2 {
				t.Fatalf("游标数组：%v, err=%v", rows, err)
			}
			for _, row := range rows {
				outer := row["payload"].([]any)
				inner := outer[0].([]any)
				if inner[0] != time.UnixMilli(7).In(loc) {
					t.Fatalf("嵌套数组转换或行隔离错误：%v", inner)
				}
				inner[0], outer[0] = "inner", "outer"
			}
			if sharedInner[0] != when || &sharedOuter[0].([]any)[0] != &sharedInner[0] {
				t.Fatal("借用的数组被结果改写")
			}
		}
	}
}

func BenchmarkMongoDecodedArrayNormalization(b *testing.B) {
	const size = 4096
	values := make(bson.A, size)
	for i := range values {
		values[i] = int32(i)
	}
	raw, err := bson.Marshal(bson.M{"values": values})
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
				result := mongoResultNormalizer{ownedDecoded: test.owned}.document(decoded, decoded, "", "")
				if result["values"].([]any)[size-1] != int32(size-1) {
					b.Fatal("数组解码不完整")
				}
			}
		})
	}
}
