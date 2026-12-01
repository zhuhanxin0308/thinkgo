package mongo

import (
	"bytes"
	"errors"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/drivertest"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/xoptions"
)

func TestMongoProjectionForEveryCursorBatch(t *testing.T) {
	objectID := bson.NewObjectID()
	document := bson.D{{Key: "_id", Value: objectID}, {Key: "code", Value: "X"}}
	for _, test := range []struct {
		projection, storage, logical, resultKey string
		includesID                              bool
	}{
		{"", "_id", "_id", "_id", true}, {"*", "_id", "_id", "_id", true},
		{"code, _id", "_id", "_id", "_id", true}, {"code", "_id", "_id", "_id", false},
		{"id,code", "_id", "id", "id", true}, {"code", "code", "code", "_id", false},
	} {
		first, next := mongoMockMultiBatchResponses("app.orders", []bson.D{document}, []bson.D{document})
		connection := newMongoMockConnection(t, first, next)
		request := newSelectRequest("orders", test.projection, newPredicate(), test.storage, "", 0, 0, nil, test.logical)
		count := 0
		err := connection.SelectEach(t.Context(), request, func(row map[string]any) bool {
			count++
			value, exists := row[test.resultKey]
			if exists != test.includesID || exists && value != objectID.Hex() || row["code"] != "X" {
				t.Errorf("第 %d 批的投影 %q 或主键别名错误：%v", count, test.projection, row)
			}
			return true
		})
		if err != nil || count != 2 {
			t.Fatalf("游标返回 %d 行，错误 %v", count, err)
		}
	}
}

func TestMongoMutationSnapshotsRemainIndependent(t *testing.T) {
	const size = 1 << 20
	payload := make([]byte, size)
	token := []byte{1, 2}
	predicate := mustTestPredicate(t, []string{"token = ?"}, []any{token})
	data := map[string]any{"payload": payload}
	insert := newInsertRequest("orders", data, "_id", false)
	update := newUpdateRequest("orders", data, predicate, "_id")
	remove := newDeleteRequest("orders", predicate, "_id", false)
	payload[0], token[0] = 3, 4
	recorder := &mongoCommandRecorder{commands: make(map[string]bson.Raw)}
	success := mongoMockSuccessResponse(bson.E{Key: "n", Value: int32(1)}, bson.E{Key: "nModified", Value: int32(1)})
	connection := newMongoMockConnectionWithMonitor(t, recorder.monitor(), success, success, success)
	inserted, err := connection.Insert(t.Context(), insert)
	if err != nil || inserted.Affected != 1 || inserted.Data["payload"].([]byte)[0] != 0 {
		t.Fatalf("插入没有使用独立的数据快照：%v", err)
	}
	inserted.Data["payload"].([]byte)[0]++
	updated, err := connection.Update(t.Context(), update)
	if err != nil || updated.Count() != 1 || updated.Data["payload"].([]byte)[0] != 0 {
		t.Fatalf("更新没有使用独立的数据快照：%v", err)
	}
	if result, err := connection.Delete(t.Context(), remove); err != nil || result.Deleted != 1 {
		t.Fatalf("删除结果错误：%v / %v", result, err)
	}
	for _, name := range []string{"update", "delete"} {
		got := recorder.filter(t, name)["token"].(bson.Binary)
		if got.Subtype != 0 || !bytes.Equal(got.Data, []byte{1, 2}) {
			t.Errorf("%s 的条件快照改变：%v", name, got)
		}
	}
	invalid := map[string]any{"bad key": "x"}
	if _, err := connection.Insert(t.Context(), newInsertRequest("orders", invalid, "_id", false)); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("插入接受了非法字段：%v", err)
	}
	if _, err := connection.Update(t.Context(), newUpdateRequest("orders", invalid, predicate, "_id")); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("更新接受了非法字段：%v", err)
	}
}

func TestMongoSharedRequestsCanRunConcurrently(t *testing.T) {
	const clients = 2
	predicate := mustTestPredicate(t, []string{"token = ?"}, []any{[]byte{1, 2}})
	update := newUpdateRequest("orders", map[string]any{"payload": []byte{3}}, predicate, "_id")
	remove := newDeleteRequest("orders", predicate, "_id", false)
	success := mongoMockSuccessResponse(bson.E{Key: "n", Value: int32(1)}, bson.E{Key: "nModified", Value: int32(1)})
	start := make(chan struct{})
	done := make(chan error, clients)
	for range clients {
		connection := newMongoMockConnection(t, success, success)
		go func() {
			<-start
			updated, err := connection.Update(t.Context(), update)
			if err == nil {
				updated.Data["payload"].([]byte)[0]++
				_, err = connection.Delete(t.Context(), remove)
			}
			done <- err
		}()
	}
	close(start)
	for range clients {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if data, err := update.DataSnapshot(); err != nil || data["payload"].([]byte)[0] != 3 {
		t.Fatalf("并发执行改变了原请求的载荷：%v / %v", data, err)
	}
}

func BenchmarkMongoRequestSnapshots(b *testing.B) {
	const size = 1 << 20
	const rowCount = 128
	payload := make([]byte, size)
	predicate, err := db.ParsePredicate([]string{"token = ?"}, []any{payload})
	if err != nil {
		b.Fatal(err)
	}
	data := map[string]any{"payload": payload}
	insert := newInsertRequest("orders", data, "_id", false)
	update := newUpdateRequest("orders", data, predicate, "_id")
	remove := newDeleteRequest("orders", predicate, "_id", false)
	selectRequest := newSelectRequest("orders", "code,name,status,version", newPredicate(), "_id", "", 0, 0, nil)
	docs := make([]bson.D, rowCount)
	for index := range docs {
		docs[index] = bson.D{{Key: "code", Value: int32(index)}}
	}
	page := mongoMockCursorResponse("app.orders", docs...)
	success := mongoMockSuccessResponse(bson.E{Key: "n", Value: int32(1)}, bson.E{Key: "nModified", Value: int32(1)})
	for _, method := range []string{"Insert", "Update", "Delete", "SelectEach"} {
		b.Run(method, func(b *testing.B) {
			deployment := drivertest.NewMockDeployment()
			opts := options.Client()
			if err := xoptions.SetInternalClientOptions(opts, "deployment", deployment); err != nil {
				b.Fatal(err)
			}
			client, err := mongo.Connect(opts)
			if err != nil {
				b.Fatal(err)
			}
			connection := NewConnectionWithDefaultBSON(client, "app", 0)
			defer connection.Close()
			b.ReportAllocs()
			for b.Loop() {
				switch method {
				case "SelectEach":
					deployment.AddResponses(page)
					count := 0
					err = connection.SelectEach(b.Context(), selectRequest, func(map[string]any) bool {
						count++
						return true
					})
					if count != rowCount {
						b.Fatal("游标行数错误", count)
					}
				case "Insert":
					deployment.AddResponses(success)
					_, err = connection.Insert(b.Context(), insert)
				case "Update":
					deployment.AddResponses(success)
					_, err = connection.Update(b.Context(), update)
				case "Delete":
					deployment.AddResponses(success)
					_, err = connection.Delete(b.Context(), remove)
				}
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
