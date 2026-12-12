package db

import (
	"database/sql"
	"database/sql/driver"
	"reflect"
	"testing"
)

func TestModelScanDTOListAllocationBudget(t *testing.T) {
	const rowsPerPage = 64
	rows := make([]map[string]any, rowsPerPage)
	for index := range rows {
		rows[index] = map[string]any{"id": int64(index + 1), "name": "商品"}
	}
	query := newModelScanQuery(rows...)
	ctx := t.Context()
	var result []modelRecordBenchmarkDTO
	target, metadata, err := modelScanDestination(&result, true)
	if err != nil {
		t.Fatal(err)
	}
	// 先测同一批字段转换本身的成本，列表另需结果切片，但不应逐行分配 DTO 副本。
	reference := make([]modelRecordBenchmarkDTO, rowsPerPage)
	fieldAllocs := testing.AllocsPerRun(10, func() {
		for index, row := range rows {
			candidate := modelScanCandidate{value: reflect.ValueOf(&reference[index]).Elem()}
			if err := mapModelScanRow(ctx, &candidate, row, metadata, false); err != nil {
				t.Fatal(err)
			}
		}
	})
	listAllocs := testing.AllocsPerRun(10, func() {
		staged, err := query.scanModelRows(ctx, target.Type(), metadata, rows, rows)
		if err != nil {
			t.Fatal(err)
		}
		result = staged.Interface().([]modelRecordBenchmarkDTO)
	})
	if !reflect.DeepEqual(result, reference) || result[rowsPerPage-1].ID != rowsPerPage {
		t.Fatal("列表与逐行映射结果不同")
	}
	if listAllocs-fieldAllocs >= rowsPerPage {
		t.Fatalf("%d 行 DTO 在字段转换外额外分配 %.0f 次", rowsPerPage, listAllocs-fieldAllocs)
	}
}

type listSnapshotText struct {
	sql.NullString
	observed *listSnapshotText
}

func (v *listSnapshotText) Value() (driver.Value, error) {
	v.observed = v
	return v.NullString.Value()
}

// 内联字段的快照回调可保留接收者；修改该地址不能改写已经交付的记录。
func TestModelScanListKeepsSnapshotReceiverIsolated(t *testing.T) {
	type item struct {
		*Model
		ID   int64
		Name listSnapshotText
	}
	model := newTypedPageSQLite(t)
	var rows []*item
	if err := model.Field("id,name").Order("id").Select(&rows); err != nil || len(rows) != 3 {
		t.Fatalf("查询用户失败: %v，行数 %d", err, len(rows))
	}
	first := rows[0]
	if first.Name.observed == nil {
		t.Fatal("记录绑定未调用字段的取值器")
	}
	first.Name.observed.String = "回调修改"
	if first.Name.String != "甲" {
		t.Fatalf("快照回调修改了已发布字段: %q", first.Name.String)
	}
	first.Name.String = "新名称"
	if err := first.SaveFields("name"); err != nil {
		t.Fatal(err)
	}
	actual, err := model.Where("id", first.ID).Value("name")
	if err != nil || actual != first.Name.String {
		t.Fatalf("持久化记录未使用最终元素: name=%v err=%v", actual, err)
	}
}

// BenchmarkModelScanDTOList 通过内存连接走公开 Select 入口，校验并测量一页四列 DTO。
func BenchmarkModelScanDTOList(b *testing.B) {
	const rowsPerPage = 64
	rows := make([]map[string]any, rowsPerPage)
	for index := range rows {
		rows[index] = map[string]any{"id": int64(index + 1), "name": "商品", "email": "buyer@example.test", "status": int64(1)}
	}
	query := newModelScanQuery(rows...)
	b.Run("Values", func(b *testing.B) {
		var result []modelRecordBenchmarkDTO
		b.ReportAllocs()
		for b.Loop() {
			if err := query.Select(&result); err != nil || len(result) != rowsPerPage || result[rowsPerPage-1].ID != rowsPerPage {
				b.Fatal("值切片查询失败", err)
			}
		}
	})
	b.Run("Pointers", func(b *testing.B) {
		var result []*modelRecordBenchmarkDTO
		b.ReportAllocs()
		for b.Loop() {
			if err := query.Select(&result); err != nil || len(result) != rowsPerPage || result[rowsPerPage-1].ID != rowsPerPage {
				b.Fatal("指针切片查询失败", err)
			}
		}
	})
}
