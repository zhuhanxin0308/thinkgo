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

// 追加一项只需要新参数；已有前缀中的字节参数不应比标量多一次分配。
func TestWhereOrSkipsDiscardedPrefixBindings(t *testing.T) {
	base := NewDB(&SQLConnection{Builder: &builder.Sqlite{}}).Table("orders")
	withBytes, withInts := base, base
	const prefixSize = 16
	for index := range prefixSize {
		withBytes = withBytes.WhereOr("payload", []byte{byte(index)})
		withInts = withInts.WhereOr("payload", index)
	}
	allocations := func(prefix *Query) float64 {
		return testing.AllocsPerRun(5, func() { _ = prefix.WhereOr("state", "ready") })
	}
	if blobs, ints := allocations(withBytes), allocations(withInts); blobs > ints {
		t.Fatalf("追加同一条件因前缀字节参数产生了多余分配: BLOB %.0f，整数 %.0f", blobs, ints)
	}
}

// 合并 OR 时旧项和新项均按当前方言编译，初始查询及已发布参数继续独立。
func TestWhereOrRendersWithCurrentDialect(t *testing.T) {
	conn := &SQLConnection{Builder: &builder.Mysql{}}
	db := NewDB(conn)
	payload := []byte("stored")
	base := db.Table("orders").Where("tenant", 1).Where("payload", payload)
	payload[0] = 'x'
	conn.Builder = &builder.Sqlite{}
	branch := base.WhereOr("status", "ready").WhereOr("archived", nil)
	sql, args, err := branch.BuildSelectSQL()
	if err != nil || !strings.Contains(sql, "`tenant` = ? AND ((\"payload\" = ? OR \"status\" = ?) OR \"archived\" IS NULL)") ||
		!reflect.DeepEqual(args, []any{1, []byte("stored"), "ready"}) {
		t.Fatalf("分组、当前方言或绑定错误: %s %v %v", sql, args, err)
	}
	args[1].([]byte)[0] = 'z'
	original, originalArgs, err := base.BuildSelectSQL()
	if err != nil || !strings.Contains(original, "`payload` = ?") || !bytes.Equal(originalArgs[1].([]byte), []byte("stored")) {
		t.Fatalf("派生分支改变了原查询: %s %v %v", original, originalArgs, err)
	}
	withLiteral := db.Table("orders").WhereLikeLiteral("name", "a%b")
	conn.Builder = &literalLikeUnknownBuilder{}
	if _, _, err := withLiteral.WhereOr("id", 1).BuildSelectSQL(); !errors.Is(err, ErrUnsupportedFeature) {
		t.Fatalf("新方言不支持已有条件时应传递错误: %v", err)
	}
}

// 微基准只测查询构造，数据、独立载荷和数据库对象均在计时区间外准备。
func BenchmarkIncrementalWhereOrBLOB(b *testing.B) {
	const payloadBytes = 1 << 10
	base := NewDB(&SQLConnection{Builder: &builder.Sqlite{}}).Table("orders")
	for _, count := range []int{32, 64, 128} {
		b.Run(fmt.Sprintf("n%d", count), func(b *testing.B) {
			values := make([][]byte, count)
			for i := range values {
				values[i] = bytes.Repeat([]byte{byte(i)}, payloadBytes)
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
			if err != nil || len(args) != count || strings.Count(sql, " OR ") != count-1 {
				b.Fatalf("查询构造结果不完整: %v", err)
			}
		})
	}
}
