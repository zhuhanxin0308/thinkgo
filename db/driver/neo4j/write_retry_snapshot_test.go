package neo4j

import (
	"context"
	"errors"
	"testing"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"
)

type retryNeoWriteSession struct {
	managedExecutorSession
}

func (s *retryNeoWriteSession) ExecuteWrite(ctx context.Context, work neo4j.ManagedTransactionWork, _ ...func(*neo4j.TransactionConfig)) (any, error) {
	tx := &retryNeoWriteTransaction{session: s}
	if _, err := work(tx); !errors.Is(err, errFirstNeoAttempt) {
		return nil, errors.New("第一次事务尝试没有触发重试")
	}
	return work(tx)
}

var errFirstNeoAttempt = errors.New("模拟事务重试")

type retryNeoWriteTransaction struct {
	neo4j.ManagedTransaction
	session *retryNeoWriteSession
}

func (tx *retryNeoWriteTransaction) Run(_ context.Context, _ string, params map[string]any) (neo4j.ResultWithContext, error) {
	payload := params["props"].(map[string]any)["payload"].([]byte)
	if payload[0] != 1 {
		return nil, errors.New("事务尝试复用了上一轮修改的参数")
	}
	payload[0]++
	tx.session.transactionRunCalls++
	if tx.session.transactionRunCalls == 1 {
		return nil, errFirstNeoAttempt
	}
	return tx.session.result, nil
}

func TestNeoWriteRetryUsesFreshNestedProperties(t *testing.T) {
	for _, update := range []bool{false, true} {
		record := &neo4j.Record{Keys: []string{"count"}, Values: []any{int64(1)}}
		session := &retryNeoWriteSession{managedExecutorSession{result: &managedExecutorResult{record: record}}}
		connection := &Neo4jConnection{Driver: &managedExecutorDriver{session: session}}
		payload := []byte{1, 9}
		data := map[string]any{"id": int64(7), "payload": payload}
		var returned map[string]any
		if update {
			predicate := mustTestPredicate(t, []string{"id = ?"}, []any{7})
			result, err := connection.Update(t.Context(), newUpdateRequest("orders", data, predicate, "id"))
			if err != nil || !result.MatchedKnown || result.Matched != 1 {
				t.Fatalf("重试后的更新匹配数错误：%v / %v", result, err)
			}
			returned = result.Data
		} else {
			result, err := connection.Insert(t.Context(), newInsertRequest("orders", data, "id", true))
			if err != nil || !result.IDKnown || result.ID != int64(7) || result.Affected != 1 {
				t.Fatalf("重试后插入数或主键丢失：%v / %v", result, err)
			}
			returned = result.Data
		}
		dataBytes := returned["payload"].([]byte)
		if session.transactionRunCalls != 2 || session.closeCalls != 1 || dataBytes[0] != 1 {
			t.Fatalf("会话未正常关闭或返回了被驱动修改的载荷：%v", returned)
		}
		dataBytes[0]++
		if payload[0] != 1 {
			t.Fatal("返回结果与调用方仍共享参数")
		}
	}
}

func BenchmarkNeoManagedBinaryWrite(b *testing.B) {
	const payloadSize = 1 << 20
	data := map[string]any{"id": int64(7), "payload": make([]byte, payloadSize)}
	insert := newInsertRequest("orders", data, "id", true)
	update := newUpdateRequest("orders", data, newPredicate(), "id")
	for _, method := range []string{"Insert", "Update"} {
		b.Run(method, func(b *testing.B) {
			record := &neo4j.Record{Keys: []string{"count"}, Values: []any{int64(1)}}
			session := &managedExecutorSession{result: &managedExecutorResult{record: record}}
			connection := &Neo4jConnection{Driver: &managedExecutorDriver{session: session}}
			if method == "Update" {
				predicate, err := NewDB(connection).Table("orders").Where("id = ?", 7).Predicate()
				if err != nil {
					b.Fatal(err)
				}
				update = newUpdateRequest("orders", data, predicate, "id")
			}
			b.ReportAllocs()
			for b.Loop() {
				var err error
				if method == "Insert" {
					_, err = connection.Insert(b.Context(), insert)
				} else {
					_, err = connection.Update(b.Context(), update)
				}
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
