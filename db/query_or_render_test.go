package db

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
)

// 两棵树只有原先绑定的字节内容不同，追加一个标量时不应为每个旧绑定再分配副本。
func TestWhereOrKeepsPreviouslyBoundBlobs(t *testing.T) {
	const leaves = 32
	base := NewDB(&SQLConnection{Builder: &builder.Sqlite{}}).Table("orders")
	build := func(value []byte) *Query {
		query := base.Where("payload", value)
		for index := 1; index < leaves; index++ {
			query = query.WhereOr("payload", value)
		}
		return query
	}
	appendAllocations := func(query *Query) float64 {
		return testing.AllocsPerRun(5, func() {
			if child := query.WhereOr("id", 7); child.err != nil {
				t.Fatal(child.err)
			}
		})
	}
	empty := appendAllocations(build(nil))
	blobs := appendAllocations(build(make([]byte, 1024)))
	if blobs-empty >= leaves {
		t.Fatalf("为 %d 个已绑定字节值追加标量，比分组相同的空字节绑定多分配 %.0f 次", leaves, blobs-empty)
	}
}

type changingORBuilder struct {
	builder.Sqlite
	prefix string
}

func (dialect *changingORBuilder) QuoteIdentifier(field string) string {
	return dialect.Sqlite.QuoteIdentifier(dialect.prefix + field)
}

// 第三方方言可以改变标识符的表示。OR 须重绘最后一项，并沿用首次绑定时取得的独立参数。
func TestWhereOrRendersExistingGroupWithCurrentBuilder(t *testing.T) {
	dialect := &changingORBuilder{prefix: "old_"}
	source := []byte("first")
	base := NewDB(&SQLConnection{Builder: dialect}).Table("orders").Where("tenant", 4).Where(func(group *ConditionGroup) {
		group.Where("payload", source).WhereOr("deleted", nil)
	})
	source[0] = 'X'
	dialect.prefix = "new_"
	branch := base.WhereOr("flag", true)
	for _, test := range []struct {
		query *Query
		where string
		args  []any
	}{
		{base, `"old_tenant" = ? AND ("old_payload" = ? OR "old_deleted" IS NULL)`, []any{4, []byte("first")}},
		{branch, `"old_tenant" = ? AND (("new_payload" = ? OR "new_deleted" IS NULL) OR "new_flag" = ?)`, []any{4, []byte("first"), true}},
		{branch.Where("tail", 8), `"old_tenant" = ? AND (("new_payload" = ? OR "new_deleted" IS NULL) OR "new_flag" = ?) AND "new_tail" = ?`, []any{4, []byte("first"), true, 8}},
	} {
		sql, args, err := test.query.BuildSelectSQL()
		if err != nil || !strings.HasSuffix(sql, " WHERE "+test.where) || !reflect.DeepEqual(args, test.args) {
			t.Fatalf("OR 分组或绑定次序变化：%s %#v %v", sql, args, err)
		}
		args[1].([]byte)[0] = 'X'
	}
}

// 旧 Raw 的占位符在后继 OR 使用的新方言下仍须验证，公开日志保留失败时的条件与绑定计数。
func TestWhereOrRevalidatesRawForTheCurrentDialect(t *testing.T) {
	connection := &SQLConnection{Builder: &builder.Pgsql{}}
	database := NewDB(connection)
	logger := &dbTestLogger{}
	database.SetLogger(logger)
	const raw = "marker = $tag$?$tag$"
	base := database.Table("orders").WhereRaw(raw)
	if _, _, err := base.BuildSelectSQL(); err != nil {
		t.Fatal(err)
	}
	connection.Builder = &builder.Sqlite{}
	if _, _, err := base.WhereOr("id", 7).BuildSelectSQL(); !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("新方言应在合并 OR 时发现占位符不匹配：%v", err)
	}
	if len(logger.errorCalls) != 1 {
		t.Fatalf("应该得到一次终端错误日志，实际 %d", len(logger.errorCalls))
	}
	fields := logger.errorCalls[0].ctx
	if fields["arg_count"] != 1 || !reflect.DeepEqual(fields["where"], []string{raw}) {
		t.Fatalf("方言复核失败后的诊断变化：%v", fields)
	}
}

func BenchmarkIncrementalWhereOrBindings(b *testing.B) {
	base := NewDB(&SQLConnection{Builder: &builder.Sqlite{}}).Table("orders")
	for _, count := range []int{2, 8, 32, 64, 128} {
		for _, size := range []int{0, 1024} {
			b.Run(fmt.Sprintf("n%d_bytes%d", count, size), func(b *testing.B) {
				values := make([]any, count)
				for index := range values {
					values[index] = index
					if size != 0 {
						values[index] = bytes.Repeat([]byte{byte(index)}, size)
					}
				}
				var query *Query
				b.ReportAllocs()
				for b.Loop() {
					query = base.Where("payload", values[0])
					for _, value := range values[1:] {
						query = query.WhereOr("payload", value)
					}
				}
				sql, args, err := query.BuildSelectSQL()
				if err != nil || !reflect.DeepEqual(args, values) || strings.Count(sql, "?") != count {
					b.Fatalf("连续 OR 的过滤条件或参数次序变化：%s %v", sql, err)
				}
			})
		}
	}
}
