package db

import (
	"bytes"
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
)

type queryPrefixValuer struct {
	calls *atomic.Int32
	bytes []byte
}

func (v queryPrefixValuer) Value() (driver.Value, error) {
	v.calls.Add(1)
	return v.bytes, nil
}

func TestWhereBranchesOwnMutableInputsAndPublishedValues(t *testing.T) {
	var calls atomic.Int32
	source := []byte("one")
	base := NewDB(&immutableQueryConnection{}).Table("orders").Where("payload", queryPrefixValuer{&calls, source})
	source[0] = 'x'
	left, right := base.Where("id", 1), base.WhereOr("id", 2)
	var done sync.WaitGroup
	for _, query := range []*Query{base, left, right, left} {
		done.Add(1)
		go func() {
			defer done.Done()
			for range 8 {
				_, args, err := query.BuildSelectSQL()
				if err != nil || len(args) == 0 {
					t.Errorf("条件分支丢失: %v %v", args, err)
					return
				}
				b, ok := args[0].([]byte)
				if !ok || !bytes.Equal(b, []byte("one")) {
					t.Errorf("不同读取共享了调用者可写字节: %v", args)
					return
				}
				b[0] = 'z'
			}
		}()
	}
	done.Wait()
	if calls.Load() != 1 {
		t.Errorf("已快照的业务值被重复求值: %d", calls.Load())
	}
}

type queryWhereEditingBuilder struct{ builder.Sqlite }

func (b *queryWhereEditingBuilder) Delete(table string, where []string) string {
	statement := b.Sqlite.Delete(table, where)
	where[0] = "changed_by_builder"
	return statement
}

func TestTransactionalBuilderCannotChangeReusableWhere(t *testing.T) {
	connection, _ := newRecordingHardeningSQLConnection(t)
	connection.Builder = &queryWhereEditingBuilder{}
	err := NewDB(connection).TransactionContext(t.Context(), func(tx *Tx) error {
		base := tx.Table("orders").Where("tenant", 7)
		for _, request := range []*Query{base.Where("id", 1), base} {
			before, _, err := request.BuildSelectSQL()
			if err != nil {
				return err
			}
			if _, err := request.Delete(); err != nil {
				return err
			}
			after, _, err := request.BuildSelectSQL()
			if err != nil {
				return err
			}
			if after != before {
				t.Errorf("方言修改了下次执行的条件: %q 与 %q", before, after)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

type queryWhereEditingConnection struct{ immutableQueryConnection }

func (*queryWhereEditingConnection) QueryContext(context.Context, string, ...any) ([]map[string]any, error) {
	return nil, nil
}

func (*queryWhereEditingConnection) ExecuteContext(_ context.Context, _ string, args ...any) (int64, error) {
	args[len(args)-1].([]byte)[0] = 'x'
	return 1, nil
}

func TestArithmeticUpdateCannotChangeReusableWhereBytes(t *testing.T) {
	base := NewDB(&queryWhereEditingConnection{}).Table("orders").Where("tenant", 7).Where("payload", []byte("one"))
	request := base.Inc("version", 1)
	if _, err := request.Update(nil); err != nil {
		t.Fatal(err)
	}
	for _, query := range []*Query{request, base} {
		_, args, err := query.BuildSelectSQL()
		if err != nil || len(args) != 2 || !bytes.Equal(args[1].([]byte), []byte("one")) {
			t.Fatalf("执行器修改了可复用查询的参数: %v %v", args, err)
		}
	}
}

func TestWherePrefixPreservesCombinedSnapshotBudgetOnDerivation(t *testing.T) {
	base := NewDB(&immutableQueryConnection{}).Table("orders")
	value := make([]int, maxDatabaseValueNodes/2)
	query := base.Where("first", value).Where("second", value)
	if _, _, err := query.BuildSelectSQL(); err != nil {
		t.Fatalf("已单独验证的条件应当可以直接构造 SQL: %v", err)
	}
	if _, _, err := query.Order("id").BuildSelectSQL(); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("派生查询必须执行既有的参数快照总预算检查: %v", err)
	}
}

func TestWherePrefixPreservesBatchBranchesRawAndBudget(t *testing.T) {
	database := NewDB(&SQLConnection{Builder: &builder.Sqlite{}})
	base := database.Table("orders").WhereField("tenant", "=", 1)
	batch := base.WhereFields([][]any{{"status", "=", 2}, {"priority", ">", 3}})
	branch := batch.WhereOr("priority", 4).WhereRaw("archived = ?", 5).WhereFields(nil)
	statement, args, err := branch.BuildSelectSQL()
	const filter = `"tenant" = ? AND "status" = ? AND ("priority" > ? OR "priority" = ?) AND archived = ?`
	if err != nil || !strings.HasSuffix(statement, filter) || !slices.Equal(args, []any{1, 2, 3, 4, 5}) {
		t.Fatalf("混合分支的 SQL 或绑定次序不正确: %q %v %v", statement, args, err)
	}
	predicate, err := branch.Predicate()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := predicate.PortableNodes(); !errors.Is(err, ErrUnsafeExpression) {
		t.Fatalf("原生条件跨分支失去了来源: %v", err)
	}
	_, before, err := batch.BuildSelectSQL()
	if err != nil || !slices.Equal(before, []any{1, 2, 3}) {
		t.Fatalf("OR 覆盖了共享的批量条件: %v %v", before, err)
	}

	free := (&builder.Sqlite{}).MaxBindParams() - len(args)
	atLimit := branch.WhereIn("id", make([]any, free)).Group("tenant")
	if _, all, err := atLimit.BuildSelectSQL(); err != nil || len(all) != free+len(args) {
		t.Fatalf("恰好达到参数预算时 SQL 丢失绑定: 数量=%d 错误=%v", len(all), err)
	}
	for _, over := range []*Query{atLimit.Where("version", 7), atLimit.HavingRaw("COUNT(*) > ?", 1)} {
		if _, _, err := over.BuildSelectSQL(); !errors.Is(err, ErrQueryArgumentsTooMany) {
			t.Errorf("跨分段追加参数未遵守方言总预算: %v", err)
		}
	}
}

type whereClock time.Time
type whereByte byte
type whereBytes []whereByte
type whereDigest [32]whereByte

func TestWhereSingleNodeTypesKeepTheirBindingAndBudget(t *testing.T) {
	at := time.Unix(42, 0).UTC()
	blob := whereBytes{1, 2, 3}
	values := []any{at, whereClock(at), blob, whereDigest{1, 2, 3}}
	query := NewDB(&immutableQueryConnection{}).Table("orders")
	for _, value := range values {
		snapshot := databaseValueSnapshot{remaining: 1}
		_, err := snapshot.snapshot(value)
		if err != nil || snapshot.remaining != 0 {
			t.Fatalf("%T 实际快照未符合单节点预算: %v", value, err)
		}
		query = query.Where("marker", value)
		if query.complexWhereArgs {
			t.Errorf("%T 单节点绑定使派生查询重扫已有参数", value)
		}
	}
	blob[0] = 9
	values[2] = whereBytes{1, 2, 3}
	_, got, err := query.BuildSelectSQL()
	if err != nil || !reflect.DeepEqual(got, values) {
		t.Fatalf("分支未保留原生参数类型或初始值: %v %v", got, err)
	}
	got[2].(whereBytes)[1] = 8
	_, again, err := query.BuildSelectSQL()
	if err != nil || !reflect.DeepEqual(again, values) {
		t.Fatalf("调用方对具名字节的更改影响了原查询: %v %v", again, err)
	}
}

func BenchmarkIncrementalWhere(b *testing.B) {
	database := NewDB(&SQLConnection{Builder: &builder.Sqlite{}})
	for _, count := range []int{1, 8, 32, 128, 256} {
		for _, payloadBytes := range []int{0, 1024} {
			b.Run(fmt.Sprintf("n%d_bytes%d", count, payloadBytes), func(b *testing.B) {
				base := database.Table("orders")
				var value any = int64(42)
				if payloadBytes > 0 {
					value = bytes.Repeat([]byte{0x44}, payloadBytes)
				}
				benchmarkIncrementalWhere(b, base, count, value)
			})
		}
	}
}

func BenchmarkIncrementalWhereNativeTypes(b *testing.B) {
	base := NewDB(&SQLConnection{Builder: &builder.Sqlite{}}).Table("orders")
	at := time.Unix(42, 0).UTC()
	for _, value := range []any{at, whereClock(at), make(whereBytes, 1024), whereDigest{1}} {
		for _, count := range []int{32, 128} {
			b.Run(fmt.Sprintf("%T/n%d", value, count), func(b *testing.B) {
				benchmarkIncrementalWhere(b, base, count, value)
			})
		}
	}
}

func benchmarkIncrementalWhere(b *testing.B, base *Query, count int, value any) {
	var query *Query
	b.ReportAllocs()
	for b.Loop() {
		query = base
		for range count {
			query = query.Where("customer_id", value)
		}
	}
	statement, args, err := query.BuildSelectSQL()
	if err != nil || len(args) != count || strings.Count(statement, "?") != count {
		b.Fatalf("条件链结果不完整: %q %v %v", statement, args, err)
	}
}
