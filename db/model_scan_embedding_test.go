package db

import (
	"errors"
	"reflect"
	"testing"
)

type ScanLedgerAmounts struct {
	January, February, March, April, May, June int64
	July, August, September, October           int64
	November, December                         int64
}

type ScanLedgerYear struct {
	*ScanLedgerAmounts
	Note string
}

type scanLedgerDTO struct{ *ScanLedgerYear }

func ledgerAmountsRow() map[string]any {
	return map[string]any{
		"january": int64(1), "february": int64(2), "march": int64(3), "april": int64(4),
		"may": int64(5), "june": int64(6), "july": int64(7), "august": int64(8),
		"september": int64(9), "october": int64(10), "november": int64(11), "december": int64(12),
	}
}

func TestModelScanReusesEmbeddedStorageAcrossColumns(t *testing.T) {
	type embedded struct{ *ScanLedgerAmounts }
	flat := &ScanLedgerAmounts{}
	nested := &embedded{ScanLedgerAmounts: &ScanLedgerAmounts{}}
	query := newModelScanQuery(ledgerAmountsRow())
	measure := func(target any) float64 {
		return testing.AllocsPerRun(12, func() {
			if found, err := query.Find(target); err != nil || !found {
				t.Fatalf("年度金额加载失败：%v", err)
			}
		})
	}
	flatAllocs, nestedAllocs := measure(flat), measure(nested)
	// 两种目标只有一个嵌入指针的差异，其隔离副本和管理开销应与列数无关。
	const maxEmbeddingOverhead = 4
	if nestedAllocs-flatAllocs > maxEmbeddingOverhead || *nested.ScanLedgerAmounts != *flat {
		t.Fatalf("单条嵌入路径产生逐列分配：平铺 %.0f，嵌入 %.0f", flatAllocs, nestedAllocs)
	}
}

func TestModelScanNestedEmbeddingsPublishAtomically(t *testing.T) {
	original := &ScanLedgerYear{ScanLedgerAmounts: &ScanLedgerAmounts{January: 99, December: 44}, Note: "保留"}
	target := scanLedgerDTO{original}
	if _, err := newModelScanQuery(map[string]any{"january": int64(1), "november": "无效"}).Find(&target); !errors.Is(err, ErrInvalidDatabaseRow) ||
		target.ScanLedgerYear != original || original.January != 99 {
		t.Fatalf("后续列出错时修改了原别名：%+v / %v", original, err)
	}
	if found, err := newModelScanQuery(map[string]any{"january": int64(1), "november": int64(11)}).Find(&target); err != nil || !found ||
		target.ScanLedgerYear == original || target.ScanLedgerAmounts == original.ScanLedgerAmounts || target.January != 1 ||
		target.November != 11 || target.December != 44 || target.Note != "保留" || original.January != 99 || original.November != 0 {
		t.Fatalf("多层部分投影未正确分离：%+v / %v", target, err)
	}
	var rows []*scanLedgerDTO
	if err := newModelScanQuery(ledgerAmountsRow(), ledgerAmountsRow()).Select(&rows); err != nil || len(rows) != 2 ||
		rows[0].ScanLedgerAmounts == rows[1].ScanLedgerAmounts || rows[0].December != 12 || rows[1].January != 1 {
		t.Fatalf("列表记录的嵌入字段不独立：%+v / %v", rows, err)
	}
	type quarters struct {
		Current  scanLedgerDTO `thinkgo:"current,readonly"`
		Previous scanLedgerDTO `thinkgo:"previous,readonly"`
	}
	report := quarters{Current: scanLedgerDTO{original}, Previous: scanLedgerDTO{original}}
	nestedRow := map[string]any{"current": map[string]any{"january": int64(1)}, "previous": map[string]any{"january": int64(2)}}
	if found, err := newModelScanQuery(nestedRow).Find(&report); err != nil || !found || report.Current.ScanLedgerAmounts == report.Previous.ScanLedgerAmounts ||
		report.Current.January != 1 || report.Previous.January != 2 || original.January != 99 {
		t.Fatalf("同类型只读关联的嵌入路径应分别拥有结果：%+v / %v", report, err)
	}
}

func BenchmarkModelScanWideEmbedding(b *testing.B) {
	query := newModelScanQuery(ledgerAmountsRow())
	if err := PrewarmModelMetadata(reflect.TypeFor[scanLedgerDTO]()); err != nil {
		b.Fatal(err)
	}
	b.Run("Find", func(b *testing.B) {
		target := scanLedgerDTO{&ScanLedgerYear{ScanLedgerAmounts: &ScanLedgerAmounts{}}}
		b.ReportAllocs()
		for b.Loop() {
			if found, err := query.Find(&target); err != nil || !found || target.December != 12 {
				b.Fatal("嵌入模型查询失败", err)
			}
		}
	})
	b.Run("Select", func(b *testing.B) {
		var rows []scanLedgerDTO
		b.ReportAllocs()
		for b.Loop() {
			if err := query.Select(&rows); err != nil || len(rows) != 1 || rows[0].December != 12 {
				b.Fatal("嵌入模型列表失败", err)
			}
		}
	})
}
