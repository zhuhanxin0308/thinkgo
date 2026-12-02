package db

import (
	"context"
	"testing"
)

const (
	receiptPageSize = 64
	receiptBytes    = 4096
)

type modelReceiptDTO struct {
	ID      int64
	Payload []byte
}

type modelReceiptConnection struct {
	modelRecordBenchmarkConnection
}

// 每次读取都产生独立的回执行和字节，模拟驱动交付新结果的所有权。
func (*modelReceiptConnection) Select(ctx context.Context, request SelectRequest) ([]map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	count := receiptPageSize
	if limit := request.Limit(); limit > 0 && limit < count {
		count = limit
	}
	rows := make([]map[string]any, count)
	for index := range rows {
		rows[index] = map[string]any{"id": int64(index + 1), "payload": make([]byte, receiptBytes)}
	}
	return rows, nil
}

func modelReceiptQuery(t testing.TB, getter bool) *ModelQuery {
	t.Helper()
	database := NewDB(&modelReceiptConnection{})
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Fatal(err)
		}
	})
	model := NewModel(database, "receipts")
	if getter {
		err := model.Getter("payload", func(value any, row map[string]any) any {
			value.([]byte)[0] = byte(row["id"].(int64))
			return value
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return model.Query()
}

// 同一结果无论是否注册原地获取器，普通 DTO 都只需要扫描目标拥有的字节。
func TestModelReceiptDTOGetterAllocation(t *testing.T) {
	plain, transformed := modelReceiptQuery(t, false), modelReceiptQuery(t, true)
	for _, count := range []int{1, receiptPageSize} {
		measure := func(query *ModelQuery, getter bool) float64 {
			return testing.AllocsPerRun(10, func() {
				var last modelReceiptDTO
				if count == 1 {
					if found, err := query.Find(&last); !found || err != nil {
						t.Fatalf("查询单张回执失败: %v", err)
					}
				} else {
					var list []modelReceiptDTO
					if err := query.Select(&list); err != nil || len(list) != count {
						t.Fatalf("查询回执列表失败: %v", err)
					}
					last = list[len(list)-1]
				}
				var expected byte
				if getter {
					expected = byte(count)
				}
				if last.ID != int64(count) || len(last.Payload) != receiptBytes || last.Payload[0] != expected {
					t.Fatalf("回执或获取器结果错误: id=%d", last.ID)
				}
			})
		}
		original, withGetter := measure(plain, false), measure(transformed, true)
		// 为获取器调度预留每行一次分配；不应为每列和字节另建整行快照。
		if withGetter > original+float64(count) {
			t.Errorf("%d 行普通 DTO 加入获取器后分配从 %.0f 次变为 %.0f 次", count, original, withGetter)
		}
	}
}

func TestModelDTOGetterSeesRelationsAndPreservesCursor(t *testing.T) {
	type user struct {
		ID      int64
		Profile *modelScanProfileDTO `thinkgo:"profile,readonly"`
	}
	model := newTypedPageSQLite(t)
	var observed map[string]any
	if err := model.Getter("id", func(_ any, row map[string]any) any {
		observed, _ = row["profile"].(map[string]any)
		return observed["id"]
	}); err != nil {
		t.Fatal(err)
	}
	page, err := SeekPage[user](model.With("profile"), 1, nil)
	if err != nil || len(page.List) != 1 || page.NextCursor != int64(1) || page.List[0].ID != 10 || page.List[0].Profile == nil {
		t.Fatalf("DTO 的关联、获取器或原始游标错误: %#v err=%v", page, err)
	}
	observed["bio"] = "外部修改"
	if page.List[0].Profile.Bio != "简介甲" {
		t.Fatal("获取器持有的关联行修改了已交付 DTO")
	}
}

func BenchmarkModelReceiptDTOWithGetter(b *testing.B) {
	query := modelReceiptQuery(b, true)
	b.Run("Find", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var receipt modelReceiptDTO
			if found, err := query.Find(&receipt); !found || err != nil || receipt.Payload[0] != 1 {
				b.Fatalf("查询单张回执失败: %v", err)
			}
		}
	})
	b.Run("Select64", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var receipts []modelReceiptDTO
			if err := query.Select(&receipts); err != nil || len(receipts) != receiptPageSize || receipts[receiptPageSize-1].Payload[0] != receiptPageSize {
				b.Fatalf("查询回执列表失败: %v", err)
			}
		}
	})
}
