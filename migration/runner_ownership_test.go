package migration

import (
	"context"
	"errors"
	"slices"
	"testing"
)

type borrowedHistoryStore struct{ migrationStoreProbe }

func TestRollbackUsesOneOrderingRulePerBatch(t *testing.T) {
	const earlier = "2026-01-01T10:00:00Z"
	const later = "2026-01-01T12:00:00Z"
	names := []string{"202608150001_first", "202608150002_second", "202608150003_third", "202608150004_fourth"}
	for _, tc := range []struct {
		name   string
		middle string
		want   []string
	}{
		{"缺失", "", []string{names[3], names[2], names[1], names[0]}},
		{"无效", "unknown", []string{names[3], names[2], names[1], names[0]}},
		{"完整且相等", later, []string{names[3], names[1], names[0], names[2]}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := NewRegistry()
			store := new(migrationStoreProbe)
			times := []string{later, tc.middle, earlier, ""}
			for i, name := range names {
				if err := registry.Register(mustMigration(t, name, firstChecksum)); err != nil {
					t.Fatal(err)
				}
				batch := int64(1)
				if i == len(names)-1 {
					batch++
				}
				store.applied = append(store.applied, History{Name: name, Checksum: firstChecksum, Batch: batch, AppliedAt: times[i]})
			}
			runner, err := NewRunner(registry, store)
			if err != nil {
				t.Fatal(err)
			}
			result, err := runner.Rollback(t.Context(), 2)
			if err != nil || !slices.Equal(result.Names, tc.want) {
				t.Fatalf("回滚顺序 %v，期望 %v，错误 %v", result.Names, tc.want, err)
			}
		})
	}
}

func (store *borrowedHistoryStore) Applied(context.Context) ([]History, error) {
	return store.applied, nil
}

// 即使倒序的第一项可回滚，选定批次中存在不可逆项时也不能重排 Store 的历史或先执行部分操作。
func TestRollbackPreflightLeavesBorrowedHistoryInPlace(t *testing.T) {
	registry := NewRegistry()
	oneWay, err := New("202608150001_one_way", firstChecksum, func(context.Context, Executor) error { return nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	reversible := mustMigration(t, "202608150002_reversible", secondChecksum)
	store := new(borrowedHistoryStore)
	for _, migration := range []Migration{oneWay, reversible} {
		if err := registry.Register(migration); err != nil {
			t.Fatal(err)
		}
		store.applied = append(store.applied, History{Name: migration.Name(), Checksum: migration.Checksum(), Batch: 1})
	}
	before := slices.Clone(store.applied)
	runner, err := NewRunner(registry, store)
	if err != nil {
		t.Fatal(err)
	}
	result, err := runner.Rollback(t.Context(), 1)
	if !errors.Is(err, ErrIrreversibleMigration) || len(result.Names) != 0 || !slices.Equal(store.applied, before) {
		t.Fatalf("预检失败污染了借出的历史：%v，变更 %v，错误 %v", store.applied, result, err)
	}
}

// Store 可以返回只读视图，再在 Revert 中原地删除。Runner 的回滚计划不能随底层数组挪动。
func TestRollbackKeepsPrivatePlanForBorrowedHistory(t *testing.T) {
	for _, batches := range []int{1, 2} {
		registry := NewRegistry()
		store := new(borrowedHistoryStore)
		names := []string{"202608150001_first", "202608150002_second", "202608150003_third", "202608150004_fourth"}
		for index, name := range names {
			current := mustMigration(t, name, firstChecksum)
			if err := registry.Register(current); err != nil {
				t.Fatal(err)
			}
			batch := int64(2)
			if index == 0 {
				batch = 1
			}
			store.applied = append(store.applied, History{Name: name, Checksum: current.Checksum(), Batch: batch})
		}
		runner, err := NewRunner(registry, store)
		if err != nil {
			t.Fatal(err)
		}
		result, err := runner.Rollback(t.Context(), batches)
		expected := slices.Clone(names)
		slices.Reverse(expected)
		if batches == 1 {
			expected = expected[:3]
		}
		if err != nil || result.Batch != 2 || !slices.Equal(result.Names, expected) || len(store.applied) != len(names)-len(expected) {
			t.Fatalf("共享历史切片导致漏回滚：批次数 %d，结果 %v，历史 %v，错误 %v", batches, result, store.applied, err)
		}
		if batches == 1 && store.applied[0].Name != names[0] {
			t.Fatal("修改了未选中的历史批次")
		}
	}
}
