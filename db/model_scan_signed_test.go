package db

import (
	"errors"
	"math"
	"strconv"
	"testing"
)

func TestModelScanSignedIntegerBoundaries(t *testing.T) {
	type source int64
	type narrow int8
	type item struct {
		Count narrow
		Total source
	}
	for _, n := range []source{math.MinInt8, math.MaxInt8} {
		q := newModelScanQuery(map[string]any{"count": n, "total": int64(math.MinInt64)})
		var dst item
		if ok, err := q.Find(&dst); !ok || err != nil || int64(dst.Count) != int64(n) || dst.Total != math.MinInt64 {
			t.Fatalf("边界结果: %#v, %v", dst, err)
		}
	}
	for _, n := range []source{math.MinInt8 - 1, math.MaxInt8 + 1} {
		q := newModelScanQuery(map[string]any{"count": source(1)}, map[string]any{"count": n})
		dst := []item{{Count: 42}}
		if err := q.Select(&dst); !errors.Is(err, strconv.ErrRange) || len(dst) != 1 || dst[0].Count != 42 {
			t.Fatalf("范围错误或部分发布: %#v, %v", dst, err)
		}
	}
}

func BenchmarkModelSelectSignedColumns(b *testing.B) {
	type row struct{ ID, Count, Total, Balance int64 }
	rows := make([]map[string]any, 64)
	for i := range rows {
		v := int64(i + 100000)
		rows[i] = map[string]any{"id": v, "count": v, "total": v, "balance": v}
	}
	q := newModelScanQuery(rows...)
	var dst []row
	b.ReportAllocs()
	for b.Loop() {
		if err := q.Select(&dst); err != nil {
			b.Fatal(err)
		}
	}
	if len(dst) != len(rows) || dst[63].Balance != 100063 {
		b.Fatal("扫描结果错误")
	}
}
