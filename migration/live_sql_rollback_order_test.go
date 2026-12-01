//go:build integration

package migration

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"testing"
	"time"

	"github.com/lib/pq"
)

// PostgreSQL 的 infinity 没有可用的应用时刻；多条记录缺乏次序时不能先调用新批次的 Down。
func TestLivePostgreSQLMigrationRollbackPreflight(t *testing.T) {
	const mode = "THINKGO_TEST_PQ_INFINITY_MAPPING"
	if os.Getenv(mode) == "1" {
		// lib/pq 的映射全进程生效且只能设置一次，在独立进程验证业务可配置的驱动行为。
		pq.EnableInfinityTs(time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC))
		exerciseLiveRollbackPreflight(t, "pgsql", "UPDATE "+migrationHistoryTable+" SET applied_at = 'infinity' WHERE name = ?")
		return
	}
	t.Run("默认解码", func(t *testing.T) {
		exerciseLiveRollbackPreflight(t, "pgsql", "UPDATE "+migrationHistoryTable+" SET applied_at = 'infinity' WHERE name = ?")
	})
	t.Run("映射到有限时间", func(t *testing.T) {
		if _, exists := os.LookupEnv("THINKGO_LIVE_PGSQL_HOST"); !exists {
			t.Skip("THINKGO_LIVE_PGSQL_* 未配置")
		}
		child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLivePostgreSQLMigrationRollbackPreflight$")
		child.Env = append(os.Environ(), mode+"=1")
		if out, err := child.CombinedOutput(); err != nil {
			t.Fatalf("独立驱动配置验证失败：%v\n%s", err, out)
		}
	})
}

func TestLiveMySQLMigrationRollbackPreflight(t *testing.T) {
	// 宽松模式写下的零日期在默认 parseTime 选项下会被解码为 Go 的零时间。
	exerciseLiveRollbackPreflight(t, "mysql", "UPDATE IGNORE "+migrationHistoryTable+" SET applied_at = '0000-00-00 00:00:00' WHERE name = ?")
}

func exerciseLiveRollbackPreflight(t *testing.T, driver, markUnknown string) {
	t.Helper()
	database, store := newLiveSQLMigrationStore(t, driver)
	ctx := t.Context()
	names := []string{"202612010001_first", "202612010002_second", "202612010003_latest"}
	var down []string
	var runner *Runner
	for _, size := range []int{2, 3} {
		registry := NewRegistry()
		for _, name := range names[:size] {
			current, err := New(name, firstChecksum, func(context.Context, Executor) error { return nil }, func(context.Context, Executor) error {
				down = append(down, name)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := registry.Register(current); err != nil {
				t.Fatal(err)
			}
		}
		var err error
		runner, err = NewRunner(registry, store)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := runner.Apply(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := database.Execute(markUnknown, names[0]); err != nil {
		t.Fatal(err)
	}
	if status, initialized, err := runner.InspectStatus(ctx); err != nil || !initialized || len(status) != len(names) {
		t.Fatalf("时间证据不完整的历史仍应可诊断：%v，%t，%v", status, initialized, err)
	}
	if result, err := runner.Rollback(ctx, 2); !errors.Is(err, ErrMigrationDrift) || len(result.Names) != 0 || len(down) != 0 {
		t.Fatalf("不可排序的旧批次应阻止所有选中回滚：%v，已调用 %v，错误 %v", result, down, err)
	}
	if history, err := store.Applied(ctx); err != nil || len(history) != len(names) {
		t.Fatalf("预检后持久历史不完整：%v，错误 %v", history, err)
	}
	if result, err := runner.Rollback(ctx, 1); err != nil || !slices.Equal(result.Names, names[2:]) || !slices.Equal(down, names[2:]) {
		t.Fatalf("仅选择独立的新批次应能回滚：%v，已调用 %v，错误 %v", result, down, err)
	}
}
